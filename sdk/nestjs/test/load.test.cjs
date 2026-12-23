"use strict";
// CommonJS 构建产物（dist/cjs）的加载测试：用 require() 加载，走的是普通 CommonJS 项目的那条路。
require("reflect-metadata");
const { test } = require("node:test");
const assert = require("node:assert/strict");
const nest = require("../dist/cjs/index.js");

test("the CommonJS build loads and exports the module", () => {
  assert.equal(typeof nest.ArkosModule.forRoot, "function");
  assert.equal(typeof nest.ArkosModule.forRootAsync, "function");
  assert.equal(typeof nest.ArkosService, "function");
  assert.equal(typeof nest.ArkosBucketInitializer, "function");
  assert.equal(typeof nest.ArkosClient, "function");
  assert.equal(typeof nest.ArkosAdminClient, "function");
});
