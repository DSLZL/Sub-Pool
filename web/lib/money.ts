export function hasCentPrecision(value: string) {
  return (value.split(".")[1]?.length ?? 0) <= 2;
}

function centsText(cents: bigint) {
  return `${cents / 100n}.${String(cents % 100n).padStart(2, "0")}`;
}

export function moneyText(value: string | null | undefined) {
  if (value == null) return null;
  const [whole, fraction = ""] = value.split(".");
  const cents = BigInt(whole.replace(/^-/, "")) * 100n + BigInt(fraction.padEnd(2, "0").slice(0, 2))
    + ((fraction[2] ?? "0") >= "5" ? 1n : 0n);
  const sign = cents > 0n && whole.startsWith("-") ? "-" : "";
  return sign + centsText(cents);
}

export function amountMoneyText(value: { numerator: string; denominator: string } | null | undefined) {
  if (!value) return null;
  const numerator = BigInt(value.numerator), denominator = BigInt(value.denominator);
  return centsText((200n * numerator + denominator) / (2n * denominator));
}
