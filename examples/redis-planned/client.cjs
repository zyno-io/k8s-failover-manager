const { randomUUID } = require("node:crypto");
const Redis = require("ioredis");

const host = process.env.SENTINEL_HOST;
const client = new Redis({
  sentinels: [{ host, port: 26379 }],
  name: "drill",
  username: "app",
  password: process.env.APP_PASSWORD,
  sentinelPassword: process.env.SENTINEL_PASSWORD,
  enableReadyCheck: false,
  enableOfflineQueue: false,
  maxRetriesPerRequest: 1,
  retryStrategy: () => 250,
  sentinelRetryStrategy: () => 250,
  connectTimeout: 2000,
  commandTimeout: 2000,
});

client.on("error", () => {});
const leaseKey = "drill:lease";
const leaseMs = 5000;
const writeWithLease = `
  if redis.call('GET', KEYS[1]) ~= ARGV[1] then return nil end
  redis.call('PEXPIRE', KEYS[1], ARGV[2])
  redis.call('SET', KEYS[2], ARGV[3], 'EX', 300)
  return redis.call('GET', KEYS[2])
`;
let next = 0;
let lastWriter;
let lease;
async function probe() {
  try {
    const writer = client.connector.stream?.remoteAddress;
    if (!writer) return;
    if (lease?.writer !== writer) lease = undefined;
    if (!lease) {
      const token = randomUUID();
      const acquired = await client.set(leaseKey, token, "PX", leaseMs, "NX");
      if (acquired !== "OK") return;
      lease = { writer, token };
    }
    const value = String(++next);
    const observed = await client.eval(writeWithLease, 2, leaseKey, "drill:client", lease.token, leaseMs, value);
    if (observed !== value) {
      lease = undefined;
      return;
    }
    if (writer !== lastWriter) {
      console.log(JSON.stringify({ writer, pid: process.pid, sequence: next, lease: "acquired" }));
      lastWriter = writer;
    }
  } catch {
    // Connection turnover is expected. Each successful write is read back.
  } finally {
    setTimeout(probe, 500);
  }
}
void probe();
process.on("SIGTERM", () => { client.disconnect(); process.exit(0); });
