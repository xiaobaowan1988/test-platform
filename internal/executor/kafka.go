package executor

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/segmentio/kafka-go/sasl/plain"

	"test-platform/internal/config"
)

// Kafka produces to / consumes from a topic.
//
//	action: produce
//	  topic, messages: [ "text" | {json} | {key: k, value: string|{json}} ]
//	action: consume
//	  topic, partition (0), from: first | <duration ago, default 5m>,
//	  count (1), timeout (10s), contains: <substring filter>, key: <key filter>
//
// Data: produce -> produced; consume -> messages [{key,value,partition,offset}], count.
// Consuming is always bounded by timeout, so it doubles as an async check.
type Kafka struct {
	env     *config.Environment
	mu      sync.Mutex
	writers map[string]*kafka.Writer
}

func NewKafka(env *config.Environment) *Kafka {
	return &Kafka{env: env, writers: map[string]*kafka.Writer{}}
}

func (k *Kafka) Type() string { return "kafka" }

func (k *Kafka) Close() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, w := range k.writers {
		w.Close()
	}
}

func brokers(ds *config.DataSource) []string {
	var out []string
	for _, b := range strings.Split(ds.Addr, ",") {
		if b = strings.TrimSpace(b); b != "" {
			out = append(out, b)
		}
	}
	return out
}

func (k *Kafka) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	ds, err := k.env.Datasource(dsName, "kafka")
	if err != nil {
		return nil, err
	}
	topic, ok := strParam(params, "topic")
	if !ok {
		return nil, fmt.Errorf("kafka: params.topic is required")
	}
	switch action, _ := strParam(params, "action"); action {
	case "produce":
		return k.produce(ctx, dsName, ds, topic, params)
	case "consume":
		return k.consume(ctx, ds, topic, params)
	default:
		return nil, fmt.Errorf("kafka: params.action must be produce or consume")
	}
}

func (k *Kafka) writer(name string, ds *config.DataSource) *kafka.Writer {
	k.mu.Lock()
	defer k.mu.Unlock()
	if w, ok := k.writers[name]; ok {
		return w
	}
	tr := &kafka.Transport{}
	if ds.TLS {
		tr.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if ds.Username != "" {
		tr.SASL = plain.Mechanism{Username: ds.Username, Password: ds.Password}
	}
	w := &kafka.Writer{Addr: kafka.TCP(brokers(ds)...), Balancer: &kafka.LeastBytes{},
		RequiredAcks: kafka.RequireAll, Transport: tr}
	k.writers[name] = w
	return w
}

// buildMessages converts the YAML messages list into kafka messages.
func buildMessages(topic string, raw any) ([]kafka.Message, error) {
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("kafka: params.messages must be a non-empty list")
	}
	var out []kafka.Message
	for i, item := range list {
		m := kafka.Message{Topic: topic}
		val := item
		if mp, ok := item.(map[string]any); ok {
			if v, has := mp["value"]; has {
				val = v
				if key, ok := mp["key"].(string); ok {
					m.Key = []byte(key)
				}
			}
		}
		switch v := val.(type) {
		case string:
			m.Value = []byte(v)
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("kafka: messages[%d]: %w", i, err)
			}
			m.Value = b
		}
		out = append(out, m)
	}
	return out, nil
}

func (k *Kafka) produce(ctx context.Context, name string, ds *config.DataSource, topic string, params map[string]any) (*Result, error) {
	msgs, err := buildMessages(topic, params["messages"])
	if err != nil {
		return nil, err
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := k.writer(name, ds).WriteMessages(wctx, msgs...); err != nil {
		return nil, fmt.Errorf("kafka: produce: %w", err)
	}
	return &Result{Data: map[string]any{"produced": int64(len(msgs))}, Raw: fmt.Sprintf("produced %d", len(msgs))}, nil
}

func (k *Kafka) consume(ctx context.Context, ds *config.DataSource, topic string, params map[string]any) (*Result, error) {
	partition := 0
	if p, ok := params["partition"].(int); ok {
		partition = p
	}
	count := 1
	if c, ok := params["count"].(int); ok && c > 0 {
		count = c
	}
	timeout := 10 * time.Second
	if s, ok := strParam(params, "timeout"); ok {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("kafka: bad timeout: %w", err)
		}
		timeout = d
	}
	from := 5 * time.Minute
	first := false
	if s, ok := strParam(params, "from"); ok {
		if s == "first" {
			first = true
		} else {
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, fmt.Errorf("kafka: bad from: %w", err)
			}
			from = d
		}
	}
	contains, _ := strParam(params, "contains")
	keyFilter, _ := strParam(params, "key")

	dialer := &kafka.Dialer{Timeout: 5 * time.Second}
	if ds.TLS {
		dialer.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if ds.Username != "" {
		dialer.SASLMechanism = plain.Mechanism{Username: ds.Username, Password: ds.Password}
	}
	r := kafka.NewReader(kafka.ReaderConfig{Brokers: brokers(ds), Topic: topic, Partition: partition, Dialer: dialer, MaxWait: 500 * time.Millisecond})
	defer r.Close()

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if first {
		_ = r.SetOffset(kafka.FirstOffset)
	} else if err := r.SetOffsetAt(cctx, time.Now().Add(-from)); err != nil {
		return nil, fmt.Errorf("kafka: seek: %w", err)
	}

	var got []any
	for len(got) < count {
		m, err := r.ReadMessage(cctx)
		if err != nil {
			return nil, fmt.Errorf("kafka: got %d/%d matching messages on %s: %w", len(got), count, topic, err)
		}
		if keyFilter != "" && string(m.Key) != keyFilter {
			continue
		}
		if contains != "" && !strings.Contains(string(m.Value), contains) {
			continue
		}
		var val any = string(m.Value)
		if j, ok := parseJSON(m.Value); ok {
			val = j
		}
		got = append(got, map[string]any{"key": string(m.Key), "value": val, "partition": int64(m.Partition), "offset": m.Offset})
	}
	raw, _ := json.Marshal(got)
	return &Result{Data: map[string]any{"messages": got, "count": int64(len(got))}, Raw: string(raw)}, nil
}
