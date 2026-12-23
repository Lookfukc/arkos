// ES 模块构建产物（dist/esm）的加载测试。
import "reflect-metadata";
import { test } from "node:test";
import assert from "node:assert/strict";
import * as nest from "../dist/esm/index.js";

test("the ES module build loads and exports the module", () => {
  assert.equal(typeof nest.ArkosModule.forRoot, "function");
  assert.equal(typeof nest.ArkosModule.forRootAsync, "function");
  assert.equal(typeof nest.ArkosService, "function");
  assert.equal(typeof nest.ArkosBucketInitializer, "function");
  assert.equal(typeof nest.ArkosClient, "function");
  assert.equal(typeof nest.ArkosAdminClient, "function");
});
