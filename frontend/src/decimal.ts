// Decimal strings are compared as scaled integers: a Number would lose
// digits and merge values the API tells apart.

const form = /^(-?)([0-9]+)(?:\.([0-9]+))?$/;

export function isDecimal(value: string): boolean {
  return form.test(value);
}

function scaled(value: string, digits: number): bigint {
  const match = form.exec(value);
  if (!match) throw new Error("not a decimal string");
  const [, sign, whole, fraction = ""] = match;
  const magnitude = BigInt(whole + fraction.padEnd(digits, "0"));
  return sign ? -magnitude : magnitude;
}

const fractionDigits = (value: string) => value.split(".")[1]?.length ?? 0;

export function compareDecimals(a: string, b: string): number {
  const digits = Math.max(fractionDigits(a), fractionDigits(b));
  const x = scaled(a, digits);
  const y = scaled(b, digits);
  return x < y ? -1 : x > y ? 1 : 0;
}
