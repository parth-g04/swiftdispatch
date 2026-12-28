// Wire format of WS /v1/ops/stream (see internal/ops/ops.go).

export interface DriverColumns {
  id: number[];
  lng: number[];
  lat: number[];
  s: number[]; // 0 AVAILABLE, 1 OFFERED, 2 ON_TRIP, 3 OFFLINE
}

export interface MapOrder {
  id: string;
  lng: number;
  lat: number;
  status: 'SEARCHING' | 'OFFERED' | string;
  vt: string;
}

export interface Arc {
  order_id: string;
  driver_id: number;
  from: [number, number];
  to: [number, number];
  eta_s: number;
  at: number; // unix ms
}

export interface SurgeCell {
  cell: string;
  m: number;
}

export interface KPI {
  open_orders: number;
  available_drivers: number;
  online_drivers: number;
  on_trip_drivers: number;
  match_rate: number;
  avg_eta_s: number;
  p90_eta_s: number;
  orders_15m: number;
  available_by_vehicle: Record<string, number> | null;
}

export interface DispatchConfig {
  strategy: string;
  batch_window_ms: number;
}

export interface Frame {
  type: 'snapshot' | 'delta';
  ts: number;
  drivers: DriverColumns;
  removed: number[];
  orders: MapOrder[];
  arcs: Arc[];
  surge: SurgeCell[];
  kpi: KPI;
  config: DispatchConfig;
  total_drivers: number;
}

export const STRATEGIES = [
  { id: 'greedy_haversine', label: 'Greedy · straight line' },
  { id: 'greedy_eta', label: 'Greedy · road ETA' },
  { id: 'hungarian', label: 'Batched Hungarian' },
] as const;
