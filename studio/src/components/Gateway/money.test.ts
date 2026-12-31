import { describe, expect, it } from "vitest";

import { eurosText, formatEuros, formatLeft, formatUsed, MOST, parseEuros } from "./money";

describe("amounts in euros", () => {
  it("reads what is typed, digit by digit", () => {
    const read: Record<string, number | null> = {
      "0": 0,
      "12": 12_000_000,
      " 12.50 ": 12_500_000,
      "12,5": 12_500_000,
      "€ 3": 3_000_000,
      "3 €": 3_000_000,
      "0.1": 100_000,
      "0.000001": 1,
      "0,1234": 123_400,
      "1.200": 1_200_000,
      "1000000000": MOST,
      // Refused rather than guessed.
      "1,200": null,
      "1 200": null,
      "1,200.50": null,
      "1.2.3": null,
      "0.0000001": null,
      "1000000001": null,
      "-1": null,
      "1e3": null,
      "": null,
      ".5": null,
      "5.": null,
      "NaN": null,
    };
    for (const [text, micros] of Object.entries(read)) expect(parseEuros(text), text).toBe(micros);
  });

  it("writes an amount the way it reads it", () => {
    for (const micros of [0, 1, 100_000, 999_999, 1_000_000, 12_500_000, 300_000_000, 1_234_567_891, MOST]) {
      expect(parseEuros(eurosText(micros)), String(micros)).toBe(micros);
    }
    expect(eurosText(300_000_000)).toBe("300");
    expect(eurosText(500_000)).toBe("0.5");
  });

  it("shows an amount under one cent instead of nothing", () => {
    expect(formatEuros(0)).toBe("€0.00");
    expect(formatEuros(213)).toBe("€0.000213");
    expect(formatEuros(12_500_000)).toBe("€12.50");
    expect(formatEuros(1_234_000_000)).toBe("€1,234.00");
    expect(formatLeft(213)).toBe("€0.000213");
    expect(formatUsed(213)).toBe("€0.000213");
  });

  it("never says that more is left than there is, nor that less was used", () => {
    expect(formatLeft(15_001)).toBe("€0.01");
    expect(formatUsed(15_001)).toBe("€0.02");
    expect(formatLeft(19_999_999)).toBe("€19.99");
    for (const whole of [10_000, 290_000, 1_150_000, 8_200_000, 87_500_000, 4_350_000_000]) {
      expect(formatLeft(whole), String(whole)).toBe(formatEuros(whole));
      expect(formatUsed(whole), String(whole)).toBe(formatEuros(whole));
    }
    // A sum on the screen is exact.
    expect(formatEuros(14_000)).toBe("€0.014");
  });
});
