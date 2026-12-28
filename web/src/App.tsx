import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import DeckGL from '@deck.gl/react';
import type { MapViewState } from '@deck.gl/core';
import { ArcLayer, BitmapLayer, IconLayer, ScatterplotLayer } from '@deck.gl/layers';
import { H3HexagonLayer, TileLayer } from '@deck.gl/geo-layers';
import { FleetBuffer, STATUS_COLORS, STATUS_NAMES, fmtSeconds, surgeColor } from './fleet';
import { STRATEGIES, type Arc, type DispatchConfig, type Frame, type KPI, type MapOrder, type SurgeCell } from './types';

const INITIAL_VIEW: MapViewState = { longitude: 79.075, latitude: 21.15, zoom: 11.6, pitch: 0, bearing: 0 };
const ARC_LIFETIME_MS = 5000;
const PIN =
  'data:image/svg+xml;charset=utf-8,' +
  encodeURIComponent(
    `<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64" viewBox="0 0 64 64"><path d="M32 2C19 2 9 12 9 25c0 17 23 37 23 37s23-20 23-37C55 12 45 2 32 2z" fill="#fff"/><circle cx="32" cy="25" r="9" fill="#000" fill-opacity=".35"/></svg>`,
  );

type Conn = 'connecting' | 'live' | 'down';

const EMPTY_KPI: KPI = {
  open_orders: 0, available_drivers: 0, online_drivers: 0, on_trip_drivers: 0, match_rate: 0,
  avg_eta_s: 0, p90_eta_s: 0, orders_15m: 0, available_by_vehicle: null,
};

function wsURL(path: string): string {
  const proto = window.location.protocol === 'https:' ? 'wss' : 'ws';
  return `${proto}://${window.location.host}${path}`;
}

export default function App() {
  const fleet = useRef(new FleetBuffer());
  const [fleetVersion, setFleetVersion] = useState(0);
  const [orders, setOrders] = useState<MapOrder[]>([]);
  const [arcs, setArcs] = useState<Arc[]>([]);
  const [surge, setSurge] = useState<SurgeCell[]>([]);
  const [kpi, setKpi] = useState<KPI>(EMPTY_KPI);
  const [config, setConfig] = useState<DispatchConfig>({ strategy: 'hungarian', batch_window_ms: 2000 });
  const [conn, setConn] = useState<Conn>('connecting');
  const [lastFrame, setLastFrame] = useState(0);
  const [now, setNow] = useState(Date.now());
  const [pending, setPending] = useState<string | null>(null);
  const [windowInput, setWindowInput] = useState('2000');
  const [layersOn, setLayersOn] = useState({ drivers: true, orders: true, arcs: true, surge: true });

  // --- live stream with automatic reconnect ------------------------------
  useEffect(() => {
    let ws: WebSocket | null = null;
    let retry = 0;
    let timer: number | undefined;
    let closed = false;
    const arcMap = new Map<string, Arc>();

    const connect = () => {
      setConn('connecting');
      ws = new WebSocket(wsURL('/v1/ops/stream'));
      ws.onopen = () => {
        retry = 0;
        setConn('live');
      };
      ws.onmessage = (ev) => {
        const f = JSON.parse(ev.data as string) as Frame;
        fleet.current.apply(f);
        setFleetVersion(fleet.current.version);
        setOrders(f.orders);
        setSurge(f.surge);
        setKpi(f.kpi);
        setConfig(f.config);
        setLastFrame(f.ts);
        for (const a of f.arcs) arcMap.set(a.order_id, a);
        const cutoff = Date.now() - ARC_LIFETIME_MS;
        for (const [k, a] of arcMap) if (a.at < cutoff) arcMap.delete(k);
        setArcs([...arcMap.values()]);
      };
      ws.onclose = () => {
        if (closed) return;
        setConn('down');
        fleet.current.reset();
        setFleetVersion(fleet.current.version);
        retry = Math.min(retry + 1, 6);
        timer = window.setTimeout(connect, 500 * 2 ** retry);
      };
      ws.onerror = () => ws?.close();
    };
    connect();
    return () => {
      closed = true;
      window.clearTimeout(timer);
      ws?.close();
    };
  }, []);

  // animation clock for fading arcs
  useEffect(() => {
    const id = window.setInterval(() => setNow(Date.now()), 100);
    return () => window.clearInterval(id);
  }, []);

  useEffect(() => setWindowInput(String(config.batch_window_ms)), [config.batch_window_ms]);

  const putConfig = useCallback(async (patch: Partial<DispatchConfig>) => {
    setPending(patch.strategy ?? 'window');
    try {
      const res = await fetch('/v1/config/dispatch', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(patch),
      });
      if (res.ok) setConfig((await res.json()) as DispatchConfig);
      else alertLater(`Config update failed: ${await res.text()}`);
    } catch (e) {
      alertLater(`Config update failed: ${String(e)}`);
    } finally {
      setPending(null);
    }
  }, []);

  // --- layers --------------------------------------------------------------
  const layers = useMemo(() => {
    const fb = fleet.current;
    return [
      new TileLayer({
        id: 'basemap',
        data: [
          'https://a.basemaps.cartocdn.com/dark_all/{z}/{x}/{y}.png',
          'https://b.basemaps.cartocdn.com/dark_all/{z}/{x}/{y}.png',
          'https://c.basemaps.cartocdn.com/dark_all/{z}/{x}/{y}.png',
        ],
        minZoom: 0,
        maxZoom: 19,
        tileSize: 256,
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        renderSubLayers: (props: any) => {
          const [[west, south], [east, north]] = props.tile.boundingBox;
          return new BitmapLayer(props, { data: null, image: props.data, bounds: [west, south, east, north] });
        },
      }),
      new H3HexagonLayer<SurgeCell>({
        id: 'surge',
        visible: layersOn.surge,
        data: surge,
        getHexagon: (d) => d.cell,
        getFillColor: (d) => surgeColor(d.m),
        getLineColor: [250, 204, 21, 90],
        lineWidthMinPixels: 1,
        extruded: false,
        pickable: true,
        updateTriggers: { getFillColor: surge },
      }),
      new ScatterplotLayer({
        id: 'drivers',
        visible: layersOn.drivers,
        data: {
          length: fb.length,
          attributes: {
            getPosition: { value: fb.positions, size: 2 },
            getFillColor: { value: fb.colors, size: 4 },
          },
        },
        radiusUnits: 'pixels',
        getRadius: 2.2,
        radiusMinPixels: 1.5,
        updateTriggers: { getPosition: fleetVersion, getFillColor: fleetVersion },
      }),
      new IconLayer<MapOrder>({
        id: 'orders',
        visible: layersOn.orders,
        data: orders,
        getPosition: (d) => [d.lng, d.lat],
        getIcon: () => ({ url: PIN, width: 64, height: 64, anchorY: 62, mask: true }),
        getColor: (d) => (d.status === 'OFFERED' ? [34, 211, 238, 255] : [245, 158, 11, 255]),
        getSize: 20,
        sizeUnits: 'pixels',
        pickable: true,
      }),
      new ArcLayer<Arc>({
        id: 'assignments',
        visible: layersOn.arcs,
        data: arcs,
        getSourcePosition: (d) => d.from,
        getTargetPosition: (d) => d.to,
        getSourceColor: (d) => [96, 165, 250, fade(d, now)],
        getTargetColor: (d) => [245, 158, 11, fade(d, now)],
        getWidth: 2.5,
        getHeight: 0.35,
        updateTriggers: { getSourceColor: now, getTargetColor: now },
      }),
    ];
  }, [fleetVersion, orders, arcs, surge, now, layersOn]);

  const stale = lastFrame > 0 && now - lastFrame > 5000;
  const byVehicle = kpi.available_by_vehicle ?? {};
  const topSurge = [...surge].sort((a, b) => b.m - a.m).slice(0, 5);

  return (
    <div className="app">
      <aside className="panel">
        <header>
          <div className="brand">
            <span className="hex" />
            <div>
              <h1>SwiftDispatch</h1>
              <p>Live operations · Nagpur</p>
            </div>
          </div>
          <span className={`conn conn-${stale ? 'down' : conn}`}>{stale ? 'stale' : conn}</span>
        </header>

        <section className="kpis">
          <Stat label="Open orders" value={kpi.open_orders.toLocaleString()} />
          <Stat label="Available drivers" value={kpi.available_drivers.toLocaleString()} />
          <Stat label="Match rate (≤60 s)" value={`${(kpi.match_rate * 100).toFixed(1)}%`} accent />
          <Stat label="Avg pickup ETA" value={fmtSeconds(kpi.avg_eta_s)} />
          <Stat label="p90 pickup ETA" value={fmtSeconds(kpi.p90_eta_s)} />
          <Stat label="Orders · 15 min" value={kpi.orders_15m.toLocaleString()} />
        </section>

        <section>
          <h2>Dispatch strategy</h2>
          <div className="strategies">
            {STRATEGIES.map((s) => (
              <button
                key={s.id}
                className={config.strategy === s.id ? 'active' : ''}
                disabled={pending !== null}
                onClick={() => putConfig({ strategy: s.id })}
              >
                {s.label}
                {pending === s.id && <span className="spinner" />}
              </button>
            ))}
          </div>
          <form
            className="window"
            onSubmit={(e) => {
              e.preventDefault();
              const v = Number(windowInput);
              if (Number.isFinite(v) && v >= 100 && v <= 30000) putConfig({ batch_window_ms: v });
            }}
          >
            <label htmlFor="bw">Batch window</label>
            <input id="bw" type="number" min={100} max={30000} step={100} value={windowInput} onChange={(e) => setWindowInput(e.target.value)} />
            <span>ms</span>
            <button type="submit" disabled={pending !== null}>Apply</button>
          </form>
        </section>

        <section>
          <h2>Fleet</h2>
          <ul className="legend">
            {STATUS_NAMES.slice(0, 3).map((name, i) => (
              <li key={name}>
                <span className="dot" style={{ background: rgba(STATUS_COLORS[i]) }} />
                {name}
                <b>{fleet.current.counts[i].toLocaleString()}</b>
              </li>
            ))}
            <li>
              <span className="pin searching" />Searching / <span className="pin offered" />offered orders
              <b>{orders.length.toLocaleString()}</b>
            </li>
          </ul>
          <div className="vehicles">
            {['2W', '3W', 'TRUCK_S', 'TRUCK_L'].map((v) => (
              <div key={v}>
                <span>{v}</span>
                <b>{(byVehicle[v] ?? 0).toLocaleString()}</b>
              </div>
            ))}
          </div>
        </section>

        <section>
          <h2>Surge · top cells</h2>
          {topSurge.length === 0 ? (
            <p className="muted">No surge right now.</p>
          ) : (
            <ul className="surge">
              {topSurge.map((c) => (
                <li key={c.cell}>
                  <code>{c.cell}</code>
                  <span className="bar" style={{ width: `${((c.m - 1) / 1.5) * 100}%`, background: rgba(surgeColor(c.m), 1) }} />
                  <b>{c.m.toFixed(2)}×</b>
                </li>
              ))}
            </ul>
          )}
        </section>

        <section className="toggles">
          {(Object.keys(layersOn) as (keyof typeof layersOn)[]).map((k) => (
            <label key={k}>
              <input type="checkbox" checked={layersOn[k]} onChange={() => setLayersOn((s) => ({ ...s, [k]: !s[k] }))} />
              {k}
            </label>
          ))}
        </section>
        <footer>
          {fleet.current.length.toLocaleString()} drivers on map · frame {lastFrame ? new Date(lastFrame).toLocaleTimeString() : '–'}
        </footer>
      </aside>

      <main className="map">
        <DeckGL
          initialViewState={INITIAL_VIEW}
          controller
          layers={layers}
          // eslint-disable-next-line @typescript-eslint/no-explicit-any
          getTooltip={(info: any) => tooltip(info)}
        />
        <div className="attribution">
          © <a href="https://www.openstreetmap.org/copyright">OpenStreetMap</a> contributors © <a href="https://carto.com/attributions">CARTO</a>
        </div>
      </main>
    </div>
  );
}

function Stat({ label, value, accent }: { label: string; value: string; accent?: boolean }) {
  return (
    <div className={`stat${accent ? ' accent' : ''}`}>
      <span>{label}</span>
      <b>{value}</b>
    </div>
  );
}

function fade(a: Arc, now: number): number {
  const age = now - a.at;
  return Math.max(0, Math.round(255 * (1 - age / ARC_LIFETIME_MS)));
}

function rgba(c: number[], alpha?: number): string {
  return `rgba(${c[0]}, ${c[1]}, ${c[2]}, ${alpha ?? c[3] / 255})`;
}

// eslint-disable-next-line @typescript-eslint/no-explicit-any
function tooltip(info: any): string | null {
  const o = info?.object;
  if (!o) return null;
  if (info.layer?.id === 'orders') return `Order ${String(o.id).slice(0, 8)} · ${o.vt} · ${o.status}`;
  if (info.layer?.id === 'surge') return `Cell ${o.cell}\nSurge ${Number(o.m).toFixed(2)}×`;
  return null;
}

function alertLater(msg: string) {
  window.setTimeout(() => window.alert(msg), 0);
}
