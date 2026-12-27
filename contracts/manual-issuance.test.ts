import assert from "node:assert/strict";
import test from "node:test";
import { manualIssuanceConfirmation, manualIssuanceInput } from "./pools";

const id = (n: number) => Buffer.alloc(16, n).toString("base64url");
const input = { source: "amount", distribution: "each", split: "single", mode: "advance", amount: "30", note: "",
  pools: [{ id: id(1), revision: "2", accounts: [id(2)] }], members: [{ id: id(3) }] };

test("manual issuance requires explicit mode, source, allocation and exact cents", () => {
  for (const mode of ["advance", "gift", "fixed", "week_extra", "raise", "permanent"]) {
    assert.ok(manualIssuanceInput.safeParse({ ...input, mode }).success);
  }
  const basis = { ...input, amount: undefined, source: "previous", distribution: "basis", split: "basis" };
  assert.ok(manualIssuanceInput.safeParse(basis).success);
  for (const patch of [{ mode: undefined }, { mode: "send" }, { amount: undefined }, { source: "reference" },
    { distribution: "individual" }, { unknown: 1 }, { members: [{ id: id(3), user: "other" }] },
    { members: [...input.members, ...input.members] }, { members: [{ id: id(3), amount: "10" }] },
    { split: "custom", members: [{ id: id(3), splits: [{ id: id(1), amount: "31" }] }] },
    ...["", "0", "00.00", "-1", "0.009", "1e1", "1000000000000", 10].map(amount => ({ amount }))]) {
    assert.equal(manualIssuanceInput.safeParse({ ...input, ...patch }).success, false);
  }
});

test("confirmation binds the exact request and accepts a positive deduction limit only", () => {
  const confirmation = { request_id: id(5), basis: "d".repeat(64), reclaim_limit: "0.01" };
  assert.ok(manualIssuanceConfirmation.safeParse(confirmation).success);
  for (const patch of [{ basis: "" }, { amount: "8" }, { reclaim_limit: "0" }, { reclaim_limit: true }]) {
    assert.equal(manualIssuanceConfirmation.safeParse({ ...confirmation, ...patch }).success, false);
  }
});
