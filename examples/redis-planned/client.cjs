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
let next = 0;
let lastWriter;
async function probe() {
  try {
    const writer = client.connector.stream?.remoteAddress;
    const value = String(++next);
    await client.set("drill:client", value, "EX", 300);
    if (await client.get("drill:client") === value && writer !== lastWriter) {
      console.log(JSON.stringify({ writer, pid: process.pid, sequence: next }));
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
