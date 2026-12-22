import assert from "node:assert/strict";
import { test } from "node:test";
import { compareDecimals, isDecimal } from "../src/decimal.ts";

test("compares without losing digits", () => {
  // Equal as a Number, different as decimals.
  assert.equal(Number("12345678901234567.00000001"), Number("12345678901234567.00000002"));
  assert.equal(compareDecimals("12345678901234567.00000001", "12345678901234567.00000002"), -1);
  assert.equal(compareDecimals("10", "9.99"), 1);
  assert.equal(compareDecimals("1.50", "1.5"), 0);
  assert.equal(compareDecimals("-0.2", "-0.1"), -1);
  assert.equal(compareDecimals("-0.0", "0"), 0);
});

test("accepts only plain decimals", () => {
  for (const good of ["0", "-1", "12.340"]) assert.ok(isDecimal(good), good);
  for (const bad of ["", " 1", "1.", ".5", "1e3", "+1", "1,5", "NaN"]) {
    assert.ok(!isDecimal(bad), bad);
    assert.throws(() => compareDecimals(bad, "1"), bad);
  }
});
