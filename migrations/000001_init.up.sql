-- SwiftDispatch schema (ARCHITECTURE.md §2) plus the columns the services need.
CREATE EXTENSION IF NOT EXISTS postgis;

CREATE TABLE drivers (
  id           BIGINT PRIMARY KEY,
  name         TEXT,
  vehicle_type TEXT CHECK (vehicle_type IN ('2W','3W','TRUCK_S','TRUCK_L')),
  rating       NUMERIC(2,1),
  created_at   TIMESTAMPTZ DEFAULT now()
);

CREATE TABLE orders (
  id                UUID PRIMARY KEY,
  customer_id       BIGINT,
  vehicle_type      TEXT,
  pickup            GEOGRAPHY(POINT),
  dropoff           GEOGRAPHY(POINT),
  pickup_cell       TEXT,                          -- H3 res 8
  status            TEXT CHECK (status IN ('SEARCHING','OFFERED','ASSIGNED','EXPIRED','CANCELLED')),
  quoted_fare_paise BIGINT,
  surge_multiplier  NUMERIC(3,2),
  created_at        TIMESTAMPTZ,
  expires_at        TIMESTAMPTZ,
  version           INT DEFAULT 0,
  -- additions
  excluded_drivers  BIGINT[] NOT NULL DEFAULT '{}', -- drivers who declined / timed out
  distance_m        INT,
  duration_s        INT
);
CREATE INDEX orders_searching_idx ON orders (created_at) WHERE status = 'SEARCHING';
CREATE INDEX orders_open_idx ON orders (status) WHERE status IN ('SEARCHING','OFFERED');
CREATE INDEX orders_created_idx ON orders (created_at);

CREATE TABLE trips (
  id           UUID PRIMARY KEY,
  order_id     UUID UNIQUE REFERENCES orders(id),   -- at most one trip per order
  driver_id    BIGINT REFERENCES drivers(id),
  status       TEXT CHECK (status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP','DELIVERED','CANCELLED')),
  pickup_eta_s INT,
  assigned_at  TIMESTAMPTZ,
  picked_up_at TIMESTAMPTZ,
  delivered_at TIMESTAMPTZ,
  strategy     TEXT,
  version      INT DEFAULT 0
);
CREATE INDEX trips_assigned_idx ON trips (assigned_at);
-- a driver can have at most one active trip (Phase 8 invariant, enforced by the DB too)
CREATE UNIQUE INDEX trips_one_active_per_driver ON trips (driver_id)
  WHERE status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP');

CREATE TABLE offers (
  id           UUID PRIMARY KEY,
  order_id     UUID REFERENCES orders(id),
  driver_id    BIGINT,
  status       TEXT CHECK (status IN ('PENDING','ACCEPTED','DECLINED','TIMEOUT')),
  created_at   TIMESTAMPTZ,
  responded_at TIMESTAMPTZ,
  eta_s        INT                                    -- addition: planned pickup ETA
);
CREATE INDEX offers_pending_idx ON offers (created_at) WHERE status = 'PENDING';
CREATE INDEX offers_order_idx ON offers (order_id);

-- Raw GPS history, one partition per day (history-writer creates them).
CREATE TABLE location_history (
  driver_id BIGINT,
  ts        TIMESTAMPTZ,
  lat       DOUBLE PRECISION,
  lng       DOUBLE PRECISION,
  speed_mps REAL
) PARTITION BY RANGE (ts);
CREATE INDEX location_history_driver_ts_idx ON location_history (driver_id, ts);
