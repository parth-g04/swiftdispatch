-- Phase 8 invariants: every count must be 0.
\echo 'drivers with more than one active trip'
SELECT count(*) AS violations FROM (
  SELECT driver_id FROM trips WHERE status IN ('ACCEPTED','ARRIVING','ARRIVED','PICKED_UP')
  GROUP BY driver_id HAVING count(*) > 1) x;
\echo 'orders with more than one trip'
SELECT count(*) AS violations FROM (SELECT order_id FROM trips GROUP BY order_id HAVING count(*) > 1) x;
\echo 'orders with more than one accepted offer'
SELECT count(*) AS violations FROM (
  SELECT order_id FROM offers WHERE status = 'ACCEPTED' GROUP BY order_id HAVING count(*) > 1) x;
\echo 'ASSIGNED orders without a trip'
SELECT count(*) AS violations FROM orders o
 WHERE o.status = 'ASSIGNED' AND NOT EXISTS (SELECT 1 FROM trips t WHERE t.order_id = o.id);
\echo 'same driver holding overlapping trips (time ranges)'
SELECT count(*) AS violations FROM trips a JOIN trips b
  ON a.driver_id = b.driver_id AND a.id < b.id
 AND tstzrange(a.assigned_at, COALESCE(a.delivered_at, 'infinity')) && tstzrange(b.assigned_at, COALESCE(b.delivered_at, 'infinity'))
 WHERE a.status <> 'CANCELLED' AND b.status <> 'CANCELLED';
