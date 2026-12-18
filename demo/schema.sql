-- 被测服务 demo 的订单表
-- 手动建库建表：mysql -uroot -p < schema.sql
CREATE DATABASE IF NOT EXISTS pay_demo;
USE pay_demo;

CREATE TABLE IF NOT EXISTS orders (
    order_id    VARCHAR(32)  NOT NULL PRIMARY KEY,
    status      VARCHAR(16)  NOT NULL,          -- CREATED / PAYING / PAID / SHIPPED / CANCELLED
    amount      BIGINT       NOT NULL,          -- 单位：分
    channel     VARCHAR(32)  NOT NULL,
    trace_id    VARCHAR(64)  NOT NULL,
    retry_count INT          NOT NULL DEFAULT 0,
    created_at  DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
