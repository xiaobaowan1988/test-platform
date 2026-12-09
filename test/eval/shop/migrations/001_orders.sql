CREATE TABLE IF NOT EXISTS orders (
  order_id   VARCHAR(32)  NOT NULL PRIMARY KEY,
  uid        VARCHAR(64)  NOT NULL,
  sku_id     VARCHAR(64)  NOT NULL,
  qty        INT          NOT NULL,
  status     VARCHAR(16)  NOT NULL,           -- NEW | PAID | CANCELLED
  created_at TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_orders_uid (uid)
);
