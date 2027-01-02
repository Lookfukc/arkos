"use strict";
// CommonJS 构建产物（dist/cjs）的测试入口：用 require() 加载，走的是普通 CommonJS 项目的那条路。
const { test } = require("node:test");
const assert = require("node:assert/strict");
const fake = require("./fake-admin.cjs");
const cases = require("./cases.cjs");
const retry = require("./retry.cjs");
const cjs = require("../dist/cjs/index.js");

test("the CommonJS build exports the clients", () => {
  assert.equal(typeof cjs.ArkosClient, "function");
  assert.equal(typeof cjs.ArkosAdminClient, "function");
  assert.equal(typeof cjs.prepareBucket, "function");
});

cases.register(test, assert, cjs.ArkosAdminClient, fake.FakeAdmin);
retry.register(test, assert, cjs.ArkosClient, cjs.ArkosAdminClient);
