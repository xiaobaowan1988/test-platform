package order

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"
)

const eventsTopic = "order-events"

type Service struct {
	DB    *sql.DB
	Redis *redis.Client
	Kafka *kafka.Writer // writes to eventsTopic
	ESURL string        // e.g. http://es:9200
}

func (s *Service) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/orders", s.create)
	mux.HandleFunc("GET /api/v1/orders/{id}", s.get)
	mux.HandleFunc("POST /api/v1/orders/{id}/cancel", s.cancel)
	return mux
}

func reply(w http.ResponseWriter, status int, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"code": code}
	if m, ok := payload.(string); ok {
		body["msg"] = m
	} else if payload != nil {
		body["data"] = payload
	}
	_ = json.NewEncoder(w).Encode(body)
}

func stockKey(sku string) string { return "stock:" + sku }

// create reserves stock in Redis, persists the order in MySQL, and lets a
// background step "settle" the payment.
func (s *Service) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UID   string `json:"uid"`
		SkuID string `json:"sku_id"`
		Qty   int    `json:"qty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.UID == "" || in.SkuID == "" || in.Qty < 1 || in.Qty > 10 {
		reply(w, 400, 40001, "invalid request: uid and sku_id required, qty must be 1..10")
		return
	}
	ctx := r.Context()

	left, err := s.Redis.DecrBy(ctx, stockKey(in.SkuID), int64(in.Qty)).Result()
	if err != nil {
		reply(w, 500, 50001, "stock service unavailable")
		return
	}
	if left < 0 { // not enough (or unknown sku): give the units back
		s.Redis.IncrBy(ctx, stockKey(in.SkuID), int64(in.Qty))
		reply(w, 409, 40901, "insufficient stock")
		return
	}

	id := newID()
	if _, err := s.DB.ExecContext(ctx,
		"INSERT INTO orders (order_id, uid, sku_id, qty, status) VALUES (?, ?, ?, ?, 'NEW')",
		id, in.UID, in.SkuID, in.Qty); err != nil {
		s.Redis.IncrBy(ctx, stockKey(in.SkuID), int64(in.Qty))
		reply(w, 500, 50002, "could not save order")
		return
	}
	go s.settle(id)
	reply(w, 200, 0, map[string]any{"order_id": id, "status": "NEW"})
}

// settle simulates the payment callback: ~300ms later the order becomes PAID,
// an ORDER_PAID event is published and the order is indexed for search.
func (s *Service) settle(id string) {
	time.Sleep(300 * time.Millisecond)
	ctx := context.Background()
	res, err := s.DB.ExecContext(ctx, "UPDATE orders SET status='PAID' WHERE order_id=? AND status='NEW'", id)
	if err != nil {
		log.Printf("settle %s: %v", id, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // cancelled in the meantime
	}
	o, err := s.load(ctx, id)
	if err != nil {
		return
	}
	s.publish(ctx, "ORDER_PAID", o)
	s.index(ctx, o)
}

type orderRow struct {
	ID     string `json:"order_id"`
	UID    string `json:"uid"`
	SkuID  string `json:"sku_id"`
	Qty    int    `json:"qty"`
	Status string `json:"status"`
}

func (s *Service) load(ctx context.Context, id string) (*orderRow, error) {
	var o orderRow
	err := s.DB.QueryRowContext(ctx, "SELECT order_id, uid, sku_id, qty, status FROM orders WHERE order_id=?", id).
		Scan(&o.ID, &o.UID, &o.SkuID, &o.Qty, &o.Status)
	return &o, err
}

func (s *Service) get(w http.ResponseWriter, r *http.Request) {
	o, err := s.load(r.Context(), r.PathValue("id"))
	if err == sql.ErrNoRows {
		reply(w, 404, 40401, "order not found")
		return
	} else if err != nil {
		reply(w, 500, 50002, "query failed")
		return
	}
	reply(w, 200, 0, o)
}

// cancel works for NEW and PAID orders: it releases the stock, tells consumers
// and updates the search index.
func (s *Service) cancel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o, err := s.load(ctx, r.PathValue("id"))
	if err == sql.ErrNoRows {
		reply(w, 404, 40401, "order not found")
		return
	} else if err != nil {
		reply(w, 500, 50002, "query failed")
		return
	}
	if o.Status == "CANCELLED" {
		reply(w, 409, 40902, "order already cancelled")
		return
	}
	res, err := s.DB.ExecContext(ctx, "UPDATE orders SET status='CANCELLED' WHERE order_id=? AND status IN ('NEW','PAID')", o.ID)
	if err != nil {
		reply(w, 500, 50002, "could not cancel")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		reply(w, 409, 40902, "order already cancelled")
		return
	}
	s.Redis.IncrBy(ctx, stockKey(o.SkuID), int64(o.Qty))
	o.Status = "CANCELLED"
	s.publish(ctx, "ORDER_CANCELLED", o)
	s.updateIndexStatus(ctx, o)
	reply(w, 200, 0, map[string]any{"order_id": o.ID, "status": "CANCELLED"})
}

func (s *Service) publish(ctx context.Context, event string, o *orderRow) {
	b, _ := json.Marshal(map[string]any{"event": event, "order_id": o.ID, "uid": o.UID, "sku_id": o.SkuID, "qty": o.Qty})
	if err := s.Kafka.WriteMessages(ctx, kafka.Message{Key: []byte(o.ID), Value: b}); err != nil {
		log.Printf("publish %s %s: %v", event, o.ID, err)
	}
}

func (s *Service) index(ctx context.Context, o *orderRow) {
	b, _ := json.Marshal(o)
	s.es(ctx, "PUT", "/orders/_doc/"+o.ID, b)
}

func (s *Service) updateIndexStatus(ctx context.Context, o *orderRow) {
	b, _ := json.Marshal(map[string]any{"doc": map[string]any{"status": o.Status}})
	s.es(ctx, "POST", "/orders/_update/"+o.ID, b)
}

func (s *Service) es(ctx context.Context, method, path string, body []byte) {
	req, _ := http.NewRequestWithContext(ctx, method, s.ESURL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("es %s %s: %v", method, path, err)
		return
	}
	resp.Body.Close()
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("O%s", hex.EncodeToString(b))
}
