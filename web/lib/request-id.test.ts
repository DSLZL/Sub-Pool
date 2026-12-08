import assert from "node:assert/strict";
import { test } from "node:test";
import { contractMismatchMessage, failureText, randomRequestID } from "./request-id";

const number = "ab".repeat(16);

test("lost replies keep the caller's wording with the request number; server answers keep their own text", () => {
  assert.equal(failureText({ status: 0, text: "网络中断 请求编号 " + number }, "读取失败"), "读取失败 请求编号 " + number);
  assert.equal(failureText({ status: 0, text: contractMismatchMessage + " 请求编号 " + number }, "读取失败"), contractMismatchMessage + "读取失败 请求编号 " + number);
  assert.equal(failureText({ status: 0, text: "网络中断" }, "读取失败"), "读取失败");
  assert.equal(failureText({ status: 409, text: "记录已变化。" }, "读取失败"), "记录已变化。");
});

test("request IDs are 128 random bits as unpadded base64url", () => {
  const ids = new Set(Array.from({ length: 100 }, randomRequestID));
  assert.equal(ids.size, 100);
  for (const id of ids) assert.match(id, /^[A-Za-z0-9_-]{21}[AQgw]$/);
});
