"use strict";
// 管理口客户端的用例。ES 模块和 CommonJS 两种构建产物各有一个入口文件，都调用这里。
function register(test, assert, ArkosAdminClient, FakeAdmin) {
  const good = { endpoint: "", username: "admin", password: "secret" };
  const key = { name: "k", grants: [{ bucket: "b", prefix: "", perm: "readwrite" }] };
  const created = (data) => [200, "ok", data];
  const keyData = { accessKey: "AK", secretKey: "SK", name: "k", grants: [], enabled: true };
  /** 第一次请求一律被拒，同时按 drop(fake) 的意思让登录状态失效 */
  const denyFirst = (drop) => (fake, auth) => {
    if (fake.keyHits === 1) {
      drop(fake);
      return [401, "登录已失效，请重新登录", null];
    }
    return created(keyData);
  };

  async function withFake(fn) {
    const fake = new FakeAdmin();
    const endpoint = await fake.start();
    try {
      await fn(fake, new ArkosAdminClient({ ...good, endpoint }));
    } finally {
      await fake.stop();
    }
  }

  test("createKey sends expiresAt for a positive expiresDays", () =>
    withFake(async (fake, admin) => {
      const before = Date.now();
      await admin.createKey({ ...key, expiresDays: 7 });
      const body = JSON.parse(fake.keyBodies[0]);
      const days = (Date.parse(body.expiresAt) - before) / 86400000;
      assert.ok(days > 6.99 && days <= 7, "expiresAt is 7 days from now, got " + days);
      assert.equal(body.expiresDays, undefined);
    }));

  test("createKey without expiry sends no expiry field", () =>
    withFake(async (fake, admin) => {
      await admin.createKey(key);
      await admin.createKey({ ...key, expiresDays: 0 });
      for (const raw of fake.keyBodies) {
        const body = JSON.parse(raw);
        assert.equal(body.expiresAt, undefined);
        assert.equal(body.expiresDays, undefined);
      }
    }));

  test("an expired token is renewed without a new login", () =>
    withFake(async (fake, admin) => {
      fake.onKey = denyFirst((f) => f.expire());
      const out = await admin.createKey(key);
      assert.equal(out.accessKey, "AK");
      assert.equal(fake.logins, 1);
      assert.equal(fake.renews, 1);
      assert.equal(fake.keyHits, 2);
    }));

  test("a dropped session is restored by logging in again", () =>
    withFake(async (fake, admin) => {
      fake.onKey = denyFirst((f) => f.dropSession());
      await admin.createKey(key);
      assert.equal(fake.logins, 2);
      assert.equal(fake.renewAttempts, 1);
      assert.equal(fake.renews, 0);
    }));

  test("bucket checks pick up a new token too", () =>
    withFake(async (fake, admin) => {
      await admin.login();
      fake.dropSession();
      assert.equal(await admin.bucketExists("exists"), true);
      assert.equal(await admin.bucketExists("missing"), false);
      assert.equal(fake.logins, 2);
    }));

  test("nothing is retried when logging in again fails", () =>
    withFake(async (fake, admin) => {
      fake.onKey = (fake2, auth) => {
        const first = denyFirst((f) => f.dropSession())(fake2, auth);
        if (first[0] === 401) fake2.setPassword("changed");
        return first;
      };
      await assert.rejects(admin.createKey(key), /arkos admin: HTTP 401: 用户名或密码不正确/);
      assert.equal(fake.logins, 1);
      assert.equal(fake.loginAttempts, 2);
      assert.equal(fake.keyHits, 1);
    }));

  test("a wrong password is not retried", () =>
    withFake(async (fake, admin) => {
      fake.setPassword("changed");
      await assert.rejects(admin.createKey(key), /arkos admin: HTTP 401: 用户名或密码不正确/);
      assert.equal(fake.loginAttempts, 1);
      assert.equal(fake.keyHits, 0);
    }));

  test("one renewal is shared by concurrent requests", () =>
    withFake(async (fake, admin) => {
      await admin.login();
      fake.hang = 40;
      fake.expire();
      const out = await Promise.all(Array.from({ length: 16 }, () => admin.createKey(key)));
      assert.equal(out.length, 16);
      assert.equal(fake.logins, 1);
      assert.equal(fake.renews, 1);
      assert.ok(fake.keyHits >= 17 && fake.keyHits <= 33, "keyHits is between 17 and 33, got " + fake.keyHits);
    }));

  test("a reply that is not JSON still reports its status and body", () =>
    withFake(async (fake, admin) => {
      fake.rawForKeys = [502, "<html>Bad Gateway</html>"];
      await assert.rejects(admin.createKey(key), /arkos admin: HTTP 502: .*Bad Gateway/);
    }));
}

module.exports = { register };
