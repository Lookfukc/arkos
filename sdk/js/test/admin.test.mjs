// ES 模块构建产物（dist/esm）的测试入口。
import { test } from "node:test";
import assert from "node:assert/strict";
import fake from "./fake-admin.cjs";
import cases from "./cases.cjs";
import retry from "./retry.cjs";
import * as esm from "../dist/esm/index.js";

test("the ES module build exports the clients", () => {
  assert.equal(typeof esm.ArkosClient, "function");
  assert.equal(typeof esm.ArkosAdminClient, "function");
  assert.equal(typeof esm.prepareBucket, "function");
});

cases.register(test, assert, esm.ArkosAdminClient, fake.FakeAdmin);
retry.register(test, assert, esm.ArkosClient, esm.ArkosAdminClient);
