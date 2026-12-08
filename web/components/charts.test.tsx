import assert from "node:assert/strict";
import { test } from "node:test";
import { renderToStaticMarkup } from "react-dom/server";
import { LineChart, ShareBar } from "./charts";
import { Val } from "./ui";

const exact = "9007199254740993.000000000000000001";

test("line chart keeps gaps unknown, exact accessible amounts and finite coordinates", () => {
  const html = renderToStaticMarkup(<LineChart labels={["one", "gap", "gap2", "zero", "other", "six"]} unit=" USD" series={[
    { name: "member", color: "red", values: [exact, null, null, "0", null, "1"] },
    { name: "other member", color: "blue", values: [null, null, null, null, "2", null] },
  ]} />);
  assert.ok(html.includes(exact + " USD"));
  assert.ok(html.includes("gap 未知"));
  assert.ok(html.includes("zero 0 USD"));
  assert.equal((html.match(/fill="var\(--unk-soft\)"/g) ?? []).length, 1);
  assert.equal((html.match(/<path /g) ?? []).length, 4);
  assert.equal((html.match(/<circle /g) ?? []).length, 4);
  assert.ok(!/NaN|Infinity/.test(html));
});

test("an isolated reported zero draws a point and a zero-only cost axis", () => {
  const html = renderToStaticMarkup(<LineChart labels={["zero"]} series={[{ name: "member", color: "red", values: ["0"] }]} />);
  assert.match(html, /<text [^>]*text-anchor="end"[^>]*>0<\/text>/);
  assert.equal((html.match(/text-anchor="end"/g) ?? []).length, 1);
  assert.match(html, /<circle [^>]*cy="236"/);
});

test("values keep native precision with break hints and show null as unknown", () => {
  assert.ok(renderToStaticMarkup(<Val v={exact} />).includes("<wbr"));
  for (const value of ["0", "0.000000000000000001", exact]) {
    assert.ok(renderToStaticMarkup(<Val v={value} prefix="$" />).replace(/<[^>]*>/g, "").includes("$" + value), value);
  }
  assert.ok(renderToStaticMarkup(<Val v={null} />).includes("未知"));
});

test("share bars keep exact shares and conceal a scoped remainder", () => {
  const parts = [{ id: "a", label: "Same name", pct: "25", color: "var(--chart-1)" }, { id: "b", label: "Same name", pct: "0.000001", color: "var(--chart-2)" }];
  const scoped = renderToStaticMarkup(<ShareBar parts={parts} unallocated={null} />);
  assert.equal(scoped.includes("未分配"), false);
  assert.ok(scoped.includes("width:25%")); assert.ok(scoped.includes("0.000001%"));
  assert.ok(renderToStaticMarkup(<ShareBar parts={parts} unallocated="74.999999" />).includes("74.999999%"));
});
