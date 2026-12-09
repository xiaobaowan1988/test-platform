package main

import (
	"database/sql"
	"log"
	"net/http"
	"os"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"

	"shop/internal/order"
)

func main() {
	db, err := sql.Open("mysql", os.Getenv("MYSQL_DSN"))
	if err != nil {
		log.Fatal(err)
	}
	svc := &order.Service{
		DB:    db,
		Redis: redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD")}),
		Kafka: &kafka.Writer{Addr: kafka.TCP(os.Getenv("KAFKA_ADDR")), Topic: "order-events", RequiredAcks: kafka.RequireAll},
		ESURL: os.Getenv("ES_ADDR"),
	}
	log.Fatal(http.ListenAndServe(os.Getenv("LISTEN"), svc.Routes()))
}
