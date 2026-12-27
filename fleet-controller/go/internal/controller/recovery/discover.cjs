const fs = require('node:fs'), path = require('node:path');
const fail = message => { throw new Error('source discovery requires stale local store resolution before source recovery: ' + message); };
const directory = file => {
  if (!fs.lstatSync(file).isDirectory() || fs.realpathSync(file) !== file) fail('noncanonical directory ' + file);
};
const regularFile = file => {
  const stat = fs.lstatSync(file);
  if (!stat.isFile() || stat.nlink !== 1 || fs.realpathSync(file) !== file) fail('noncanonical file ' + file);
  return stat;
};
function readConfig(file) {
  const fd = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
  try {
    const opened = fs.fstatSync(fd, { bigint: true });
    const current = fs.lstatSync(file, { bigint: true });
    if (!opened.isFile() || opened.nlink !== 1n || opened.dev !== current.dev || opened.ino !== current.ino ||
        fs.realpathSync(file) !== file) fail('noncanonical serving config');
    if (opened.size > 4n * 1024n * 1024n) fail('config exceeds discovery bound');
    const bytes = Buffer.alloc(Number(opened.size) + 1);
    let count = 0;
    while (count < bytes.length) {
      const read = fs.readSync(fd, bytes, count, bytes.length - count, null);
      if (!read) break;
      count += read;
    }
    if (BigInt(count) !== opened.size) fail('serving config changed during discovery');
    return bytes.subarray(0, count);
  } finally {
    fs.closeSync(fd);
  }
}
function configuration(root) {
  const configPath = path.resolve(process.env.OPENCLAW_CONFIG_PATH || path.join(root, 'openclaw.json'));
  const configBytes = readConfig(configPath), config = JSON.parse(configBytes.toString('utf8'));
  if (config.agents?.ownership !== 'explicit' || !config.agents.entries || typeof config.agents.entries !== 'object' ||
      Array.isArray(config.agents.entries) || config.agents.list !== undefined) fail('canonical explicit agent entries required');
  if (config.session?.store !== undefined) fail('custom session discovery root requires operator review');
  return { config, configBytes, configPath };
}

function roster(input, config, agentsRoot) {
  const selected = new Map();
  for (const store of input.stores) {
    if (!/^octogee-[a-z0-9][a-z0-9_-]*-coach$/.test(store.agentId) || selected.has(store.agentId) ||
        !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(store.storeId) ||
        !/^[a-z_][a-z0-9_]{0,62}$/.test(store.schema)) fail('captured agent roster is invalid');
    selected.set(store.agentId, store);
  }
  if (!selected.size) fail('captured agent roster is empty');
  const serviceId = 'octogee-unmatched-route';
  if (config.agents.entries[serviceId] || config.bindings?.some(binding => binding.agentId === serviceId)) selected.set(serviceId, null);
  for (const [agentId, entry] of Object.entries(config.agents.entries)) {
    if (entry?.agentDir !== undefined && entry.agentDir !== path.join(agentsRoot, agentId, 'agent')) fail('custom agent discovery path: ' + agentId);
  }
  return selected;
}

function readIdentities(files) {
  const { DatabaseSync } = require('node:sqlite'), identities = [];
  for (const { agentId, expected, file } of files) {
    const db = new DatabaseSync(file, { readOnly: true });
    let rows;
    try { rows = db.prepare('SELECT store_id, engine, schema FROM openclaw_engine_anchor').all(); }
    finally { db.close(); }
    const row = rows[0];
    if (rows.length !== 1 || row.engine !== 'postgres' ||
        !/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(row.store_id) ||
        !/^[a-z_][a-z0-9_]{0,62}$/.test(row.schema) ||
        expected && (row.store_id !== expected.storeId || row.schema !== expected.schema) ||
        identities.some(identity => identity.storeId === row.store_id || identity.schema === row.schema)) fail('PostgreSQL anchor identity changed: ' + agentId);
    identities.push({ agentId, storeId: row.store_id, schema: row.schema });
    regularFile(file);
  }
  return identities;
}

module.exports = function discover(input) {
  if (!input.podUid || process.env.POD_UID !== input.podUid) fail('retained Pod identity changed');
  const root = path.resolve(process.env.OPENCLAW_STATE_DIR || process.env.OPENCLAW_DIR || '/home/node/.openclaw');
  directory(root);
  const { config, configBytes, configPath } = configuration(root);
  const agentsRoot = path.join(root, 'agents'); directory(agentsRoot);
  const selected = roster(input, config, agentsRoot);
  const entries = fs.readdirSync(agentsRoot, { withFileTypes: true });
  if (entries.length > 4096) fail('agent directory count exceeds discovery bound');
  if (entries.some(entry => entry.isSymbolicLink())) fail('symlink in agent discovery root');
  // Distinguish a roster conflict from a failed exec without exporting names.
  if (entries.some(entry => entry.isDirectory() && !selected.has(entry.name))) {
    return { version: 1, podUid: input.podUid, refusal: 'unexpected-agent-directory' };
  }
  const files = [...selected].map(([agentId, expected]) => {
    const agentRoot = path.join(agentsRoot, agentId); directory(agentRoot);
    const agentDir = path.join(agentRoot, 'agent'); directory(agentDir);
    const file = path.join(agentDir, 'openclaw-agent.sqlite'); regularFile(file);
    const sessions = path.join(agentRoot, 'sessions');
    if (fs.existsSync(sessions)) directory(sessions);
    return { agentId, expected, file };
  });
  const identities = readIdentities(files);
  if (!readConfig(configPath).equals(configBytes)) fail('serving config changed during discovery');
  directory(agentsRoot);
  if (JSON.stringify(fs.readdirSync(agentsRoot).sort()) !== JSON.stringify(entries.map(entry => entry.name).sort())) fail('agent discovery roster changed');
  return { version: 1, podUid: input.podUid, agentIds: identities.map(identity => identity.agentId).sort() };
};
