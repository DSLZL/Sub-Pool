import assert from "node:assert/strict";
import { test } from "node:test";
import { amountMoneyText, hasCentPrecision, moneyText } from "./money";

test("money text preserves known zero and rounds decimal strings exactly", () => {
  assert.equal(moneyText(null), null);
  assert.equal(moneyText("0"), "0.00");
  assert.equal(moneyText("-0.004"), "0.00");
  assert.equal(moneyText("-1.005"), "-1.01");
  assert.equal(moneyText("99999999999999999.999"), "100000000000000000.00");
  assert.equal(amountMoneyText({ numerator: "201", denominator: "200" }), "1.01");
  assert.equal(hasCentPrecision("12.30"), true);
  assert.equal(hasCentPrecision("12.300"), false);
});
