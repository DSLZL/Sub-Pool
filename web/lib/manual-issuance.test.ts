import assert from "node:assert/strict";
import test from "node:test";
import type { ManualIssuanceItem, PoolContract } from "@sub-pool/contracts/pools";
import { currentManualItems, manualMembers, manualTotal, reclaimLimit } from "./manual-issuance";

test("member choices merge only selected contracts and retain per-pool weights", () => {
  const pool = (id: string, share: string) => ({ pool_id: id, name: id,
    participants: [{ id: "member", name: "M", share_percent: share }] }) as PoolContract;
  const a = pool("a", "60"), b = pool("b", "25");
  assert.deepEqual(manualMembers([a])[0].pools, [{ id: "a", name: "a", share: "60" }]);
  const rows = manualMembers([a, b]);
  assert.equal(rows.length, 1);
  assert.deepEqual(rows[0].pools.map(p => p.share), ["60", "25"]);
});

test("net credits still need individual reclaim consent, old attempts do not enter totals", () => {
  const mixed = { request_id: "new", replaces: "old", issuance: { amount: "50", reclaim: { amount: "30" }, delta: "20" } } as ManualIssuanceItem;
  assert.equal(reclaimLimit(mixed), "30");
  assert.equal(reclaimLimit({ ...mixed, issuance: undefined }), undefined);
  assert.deepEqual(currentManualItems([{ request_id: "old" } as ManualIssuanceItem, mixed]), [mixed]);
  assert.equal(manualTotal(["0.01", "999999999999.99", "-0.02"]), "999999999999.98");
  assert.equal(manualTotal(["0.05", "-0.06"]), "-0.01");
});
