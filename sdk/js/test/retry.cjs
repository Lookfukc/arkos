"use strict";
// 超时和重试的用例：假的 arkos（数据口和管理口），按路径给脚本。ES 模块和 CommonJS 两种构建产物各有一个入口文件。
const http = require("node:http");

/** 假的 arkos。route(path, handler) 给一个路径定脚本：handler(req, res, hit)，hit 是这个路径第几次被请求。 */
class Fake {
  constructor() {
    this.routes = new Map();
    this.hits = new Map();
    this.bodies = new Map();
  }

  route(path, handler) {
    this.routes.set(path, handler);
  }

  start() {
    return new Promise((resolve) => {
      this.server = http.createServer((req, res) => {
        const path = req.url.split("?")[0];
        const hit = (this.hits.get(path) || 0) + 1;
        this.hits.set(path, hit);
        const chunks = [];
        req.on("data", (chunk) => chunks.push(chunk));
        req.on("end", () => {
          const body = Buffer.concat(chunks);
          this.bodies.set(path, (this.bodies.get(path) || []).concat([body]));
          const handler = this.routes.get(path);
          if (!handler) {
            res.writeHead(404, { "Content-Type": "application/xml" });
            res.end("<Error><Code>NoSuchBucket</Code></Error>");
            return;
          }
          handler(req, res, hit);
        });
      });
      this.server.listen(0, "127.0.0.1", () => resolve("http://127.0.0.1:" + this.server.address().port));
    });
  }

  stop() {
    this.server.closeAllConnections();
    return new Promise((resolve) => this.server.close(resolve));
  }
}

const xml = (res, status, text) => {
  res.writeHead(status, { "Content-Type": "application/xml" });
  res.end(text);
};
const unavailable = (res) => xml(res, 503, "<Error><Code>ServiceUnavailable</Code><Message>暂时不可用，请稍后重试</Message></Error>");
const ok = (res, body, headers = {}) => {
  res.writeHead(200, { "Content-Type": "application/octet-stream", ETag: '"etag"', ...headers });
  res.end(body);
};

function register(test, assert, ArkosClient, ArkosAdminClient) {
  async function withFake(fn, opts = {}) {
    const fake = new Fake();
    const endpoint = await fake.start();
    try {
      await fn(fake, new ArkosClient({ endpoint, accessKey: "AK", secretKey: "SK", retryDelayMs: 20, ...opts }), endpoint);
    } finally {
      await fake.stop();
    }
  }

  test("reads are retried while the server says it is unavailable", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res, hit) => (hit < 3 ? unavailable(res) : ok(res, "payload")));
      const { data } = await client.get("b", "k");
      assert.equal(data.toString(), "payload");
      assert.equal(fake.hits.get("/b/k"), 3);
    }));

  test("a write is retried with its whole body each time", () =>
    withFake(async (fake, client) => {
      const big = Buffer.alloc(1024 * 1024, 7);
      fake.route("/b/k", async (req, res, hit) => {
        if (hit < 3) return unavailable(res);
        ok(res, "");
      });
      await client.put("b", "k", big);
      assert.equal(fake.hits.get("/b/k"), 3);
      for (const body of fake.bodies.get("/b/k")) {
        assert.equal(body.length, big.length);
        assert.ok(body.equals(big), "every attempt carried the whole body");
      }
    }));

  test("listing is retried while the server says it is unavailable", () =>
    withFake(async (fake, client) => {
      fake.route("/b", (req, res, hit) => (hit < 2 ? unavailable(res) : xml(res, 200, '<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>')));
      assert.deepEqual(await client.list("b"), []);
      assert.equal(fake.hits.get("/b"), 2);
    }));

  test("a dropped connection is retried for a read and not for a write", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res, hit) => {
        if (req.method === "GET" && hit === 1) return void req.socket.destroy();
        if (req.method === "PUT") return void req.socket.destroy();
        return ok(res, "payload");
      });
      assert.equal((await client.get("b", "k")).data.toString(), "payload");
      assert.equal(fake.hits.get("/b/k"), 2);
      await assert.rejects(client.put("b", "k", "x"), (err) => err instanceof Error && err.name !== "AbortError");
      assert.equal(fake.hits.get("/b/k"), 3, "the write was sent once");
    }));

  test("retrying stops at the limit and the error is the last answer", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res) => unavailable(res));
      await assert.rejects(client.get("b", "k"), /HTTP 503/);
      assert.equal(fake.hits.get("/b/k"), 4);
    }));

  test("maxRetries -1 turns retrying off", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res) => unavailable(res));
      await assert.rejects(client.get("b", "k"), /HTTP 503/);
      assert.equal(fake.hits.get("/b/k"), 1);
    }, { maxRetries: -1 }));

  test("the wait asked for in Retry-After is honoured", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res, hit) => {
        if (hit === 1) {
          res.writeHead(503, { "Content-Type": "application/xml", "Retry-After": "1" });
          res.end("<Error/>");
          return;
        }
        ok(res, "payload");
      });
      const before = Date.now();
      await client.get("b", "k");
      assert.ok(Date.now() - before >= 950, "waited about a second, got " + (Date.now() - before));
    }));

  test("waiting for the answer has a limit and is not retried", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", () => undefined); // 不应答
      const before = Date.now();
      await assert.rejects(client.get("b", "k"), /没有等到服务器的应答/);
      assert.ok(Date.now() - before < 5000, "gave up quickly, took " + (Date.now() - before));
      assert.equal(fake.hits.get("/b/k"), 1);
    }, { responseHeaderTimeoutMs: 300 }));

  test("a slow download is not cut off once the answer has begun", () =>
    withFake(async (fake, client) => {
      fake.route("/b/k", (req, res) => {
        res.writeHead(200, { "Content-Type": "application/octet-stream", ETag: '"etag"' });
        let left = 6;
        const step = () => {
          if (left-- > 0) {
            res.write("chunk-");
            setTimeout(step, 150);
          } else {
            res.end();
          }
        };
        step();
      });
      const { data } = await client.get("b", "k");
      assert.equal(data.toString(), "chunk-".repeat(6));
    }, { responseHeaderTimeoutMs: 200 }));

  test("admin calls are retried while the admin port says it is unavailable", async () => {
    const fake = new Fake();
    const endpoint = await fake.start();
    try {
      const json = (status, payload) => (res) => {
        const headers = { "Content-Type": "application/json" };
        if (status === 503) headers["Retry-After"] = "0";
        res.writeHead(status, headers);
        res.end(JSON.stringify(payload));
      };
      fake.route("/api/v1/auth/login", (req, res) => json(200, { code: 200, msg: "ok", data: { accessToken: "t1", refreshToken: "r1" } })(res));
      fake.route("/api/v1/keys", (req, res, hit) =>
        (hit < 3
          ? json(503, { code: 503, msg: "暂时不可用，请稍后重试", data: null })
          : json(200, { code: 200, msg: "ok", data: { accessKey: "AK", secretKey: "SK", name: "k" } }))(res),
      );
      const admin = new ArkosAdminClient({ endpoint, username: "admin", password: "pw", retryDelayMs: 20 });
      const created = await admin.createKey({ name: "k", grants: [] });
      assert.equal(created.secretKey, "SK");
      assert.equal(fake.hits.get("/api/v1/keys"), 3);
    } finally {
      await fake.stop();
    }
  });

  test("an admin call gives up when no answer comes in time", async () => {
    const fake = new Fake();
    const endpoint = await fake.start();
    try {
      fake.route("/api/v1/auth/login", () => undefined); // 不应答
      const admin = new ArkosAdminClient({ endpoint, username: "admin", password: "pw", timeoutMs: 300 });
      const before = Date.now();
      await assert.rejects(admin.createBucket("b"), /超过了 300 毫秒/);
      assert.ok(Date.now() - before < 5000, "gave up quickly, took " + (Date.now() - before));
      assert.equal(fake.hits.get("/api/v1/auth/login"), 1);
    } finally {
      await fake.stop();
    }
  });
}

module.exports = { register };
