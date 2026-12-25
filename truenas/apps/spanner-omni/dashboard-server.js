'use strict';

const base = '/app/node_modules/@google-cloud/spannercg/dist';
const { resolveRegistryCoords } = require(`${base}/db/attach-resolver`);
const { fromConnectionProfile, toConnectionProfile } = require(`${base}/db/connection-profile`);
const { collectPortalData } = require(`${base}/portal/collect`);
const { startDashboard } = require(`${base}/portal/dashboard`);
const { SpannerStore } = require(`${base}/db/spanner-store`);
const {
  searchSymbol,
  suggestSymbols,
  getFileForViewer,
  buildSymbolGraph,
  expandCallers,
  popularSymbolHint,
} = require(`${base}/portal/code-search`);

async function main() {
  const registryConfig = resolveRegistryCoords();
  if (!registryConfig) {
    console.error('Missing SpannerCG backend configuration (set SPANNERCG_SPANNER_BACKEND=omni).');
    process.exit(1);
  }
  const host = process.env.DASHBOARD_HOST || '0.0.0.0';
  const port = Number(process.env.DASHBOARD_PORT || '7317');
  const searchStores = new Map();
  const storeStamps = new Map();
  const hintCache = new Map();

  const evictDb = (db) => {
    const old = searchStores.get(db);
    if (old) {
      searchStores.delete(db);
      old.close().catch(() => {});
    }
    hintCache.delete(db);
  };

  const collect = async () => {
    const data = await collectPortalData({
      registry: registryConfig,
      project: registryConfig.gcpProjectId ?? null,
      nowMs: Date.now(),
    });
    for (const r of data.repos || []) {
      const db = r.identity?.graphDatabase;
      if (!db) continue;
      const stamp = `${r.freshness?.headShaFull ?? ''}:${r.freshness?.indexedAtMs ?? ''}`;
      const prev = storeStamps.get(db);
      if (prev !== undefined && prev !== stamp) {
        evictDb(db);
      }
      storeStamps.set(db, stamp);
    }
    return data;
  };

  const storeFor = (db) => {
    let st = searchStores.get(db);
    if (!st) {
      st = SpannerStore.open({
        ...fromConnectionProfile(toConnectionProfile(registryConfig)),
        database: db,
      });
      searchStores.set(db, st);
    }
    return st;
  };

  const handle = await startDashboard({
    host,
    port,
    cacheMs: 30000,
    collect,
    search: (db, symbol, offset) => searchSymbol(storeFor(db), symbol, { offset }),
    suggest: (db, prefix) => suggestSymbols(storeFor(db), prefix),
    fileView: (db, filePath, symbol) => getFileForViewer(storeFor(db), filePath, symbol),
    graph: (db, req) =>
      req.nodeId ? expandCallers(storeFor(db), req.nodeId) : buildSymbolGraph(storeFor(db), req.symbol ?? ''),
    hint: (db) => {
      let p = hintCache.get(db);
      if (!p) {
        p = popularSymbolHint(storeFor(db)).then((symbol) => ({ symbol }));
        hintCache.set(db, p);
      }
      return p;
    },
  });

  // Zero-overhead health endpoint for Envoy probes so 30s health checks never
  // call collectPortalData() or open Spanner clients.
  const origListeners = handle.server.listeners('request');
  handle.server.removeAllListeners('request');
  handle.server.on('request', (req, res) => {
    if ((req.url || '').split('?')[0] === '/healthz') {
      res.writeHead(200, { 'content-type': 'text/plain', 'cache-control': 'no-store' });
      res.end('ok\n');
      return;
    }
    for (const fn of origListeners) {
      fn.call(handle.server, req, res);
    }
  });
  console.log(`SpannerCG dashboard listening on ${host}:${port} (${handle.url})`);

  const shutdown = async () => {
    try {
      await handle.close();
    } catch {}
    for (const st of searchStores.values()) {
      try {
        await st.close();
      } catch {}
    }
    process.exit(0);
  };
  process.on('SIGINT', shutdown);
  process.on('SIGTERM', shutdown);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
