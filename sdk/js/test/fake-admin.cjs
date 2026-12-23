"use strict";
// 假的 arkos 管理口：只实现 SDK 会用到的几个接口，登录状态由测试随意改动。
const http = require("node:http");

const DENIED = { code: 401, msg: "登录已失效，请重新登录", data: null };

class FakeAdmin {
  constructor() {
    this.password = "secret";
    this.token = "t1";
    this.refresh = "r1";
    this.buckets = new Set(["exists"]);
    /** 对 /api/v1/keys 的请求，先交给它处理：返回 [状态码, 说明, data]；为空时按登录状态回答 */
    this.onKey = null;
    /** /api/v1/keys 的延迟（毫秒），用来让多个请求撞在一起 */
    this.hang = 0;
    /** 不经过 JSON 的回答：[状态码, 正文] */
    this.rawForKeys = null;
    this.logins = 0;
    this.loginAttempts = 0;
    this.renews = 0;
    this.renewAttempts = 0;
    this.keyHits = 0;
    this.keyBodies = [];
  }

  start() {
    return new Promise((resolve) => {
      this.server = http.createServer((req, res) => {
        this.handle(req, res);
      });
      this.server.listen(0, "127.0.0.1", () => {
        resolve("http://127.0.0.1:" + this.server.address().port);
      });
    });
  }

  stop() {
    return new Promise((resolve) => {
      this.server.close(resolve);
    });
  }

  expire() {
    this.token = "t-dead";
  }

  dropSession() {
    this.token = "t-dead";
    this.refresh = "";
  }

  setPassword(password) {
    this.password = password;
  }

  signedIn(auth) {
    return auth === "Bearer " + this.token;
  }

  reply(res, status, payload) {
    const text = JSON.stringify(payload);
    res.writeHead(status, { "Content-Type": "application/json" });
    res.end(text);
  }

  readBody(req) {
    return new Promise((resolve) => {
      const chunks = [];
      req.on("data", (chunk) => chunks.push(chunk));
      req.on("end", () => resolve(Buffer.concat(chunks).toString("utf8")));
    });
  }

  async handle(req, res) {
    const path = new URL(req.url, "http://localhost").pathname;
    const body = await this.readBody(req);
    const auth = req.headers.authorization || "";

    if (path === "/api/v1/auth/login") {
      this.loginAttempts += 1;
      let creds = {};
      try {
        creds = JSON.parse(body || "{}");
      } catch {
        creds = {};
      }
      if (creds.username !== "admin" || creds.password !== this.password) {
        return this.reply(res, 401, { code: 401, msg: "用户名或密码不正确", data: null });
      }
      this.logins += 1;
      this.token = "t" + this.logins;
      this.refresh = "r" + this.logins;
      return this.reply(res, 200, {
        code: 200,
        msg: "ok",
        data: { accessToken: this.token, refreshToken: this.refresh, tokenType: "Bearer" },
      });
    }

    if (path === "/api/v1/auth/refresh") {
      this.renewAttempts += 1;
      let creds = {};
      try {
        creds = JSON.parse(body || "{}");
      } catch {
        creds = {};
      }
      if (!this.refresh || creds.refreshToken !== this.refresh) return this.reply(res, 401, DENIED);
      this.renews += 1;
      this.token = "t" + this.logins + "-" + this.renews;
      this.refresh = "r" + this.logins + "-" + this.renews;
      return this.reply(res, 200, {
        code: 200,
        msg: "ok",
        data: { accessToken: this.token, refreshToken: this.refresh, tokenType: "Bearer" },
      });
    }

    if (path.startsWith("/api/v1/buckets/")) {
      if (!this.signedIn(auth)) return this.reply(res, 401, DENIED);
      const name = decodeURIComponent(path.slice("/api/v1/buckets/".length));
      if (!this.buckets.has(name)) return this.reply(res, 404, { code: 404, msg: "存储桶不存在", data: null });
      return this.reply(res, 200, { code: 200, msg: "ok", data: { name, publicRead: false } });
    }

    if (path === "/api/v1/keys" && req.method === "POST") {
      if (this.hang) await new Promise((resolve) => setTimeout(resolve, this.hang));
      this.keyHits += 1;
      this.keyBodies.push(body);
      if (this.rawForKeys) {
        res.writeHead(this.rawForKeys[0], { "Content-Type": "text/html" });
        return res.end(this.rawForKeys[1]);
      }
      if (this.onKey) {
        const [status, msg, data] = this.onKey(this, auth);
        return this.reply(res, status, { code: status, msg, data });
      }
      if (!this.signedIn(auth)) return this.reply(res, 401, DENIED);
      return this.reply(res, 200, {
        code: 200,
        msg: "ok",
        data: { accessKey: "AK", secretKey: "SK", name: "k", grants: [], enabled: true },
      });
    }

    this.reply(res, 404, { code: 404, msg: "not found", data: null });
  }
}

module.exports = { FakeAdmin };
