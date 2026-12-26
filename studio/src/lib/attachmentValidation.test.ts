import { describe, expect, it } from "vitest";
import {
  formatBytes,
  validateAttachment,
  totalSize,
} from "./attachmentValidation";
import type { AttachmentField, UploadLimits } from "../api/types";

const limits = (overrides: Partial<UploadLimits> = {}): UploadLimits => ({
  max_file_size: 50 * 1024 * 1024,
  max_total_size: 250 * 1024 * 1024,
  max_files_per_run: 10,
  allowed_mime: ["image/*", "application/pdf", "text/*"],
  ...overrides,
});

const file = (name: string, size: number, type: string): File => {
  const blob = new Blob([new Uint8Array(size)], { type });
  return new File([blob], name, { type });
};

const imageField: AttachmentField = { name: "logo", type: "image" };

describe("formatBytes", () => {
  it("formats small sizes in bytes", () => {
    expect(formatBytes(512)).toBe("512 B");
  });
  it("formats KB/MB", () => {
    expect(formatBytes(2048)).toBe("2.0 KB");
    expect(formatBytes(50 * 1024 * 1024)).toBe("50 MB");
  });
});

describe("validateAttachment", () => {
  it("accepts a valid PNG against image field", () => {
    const r = validateAttachment(file("logo.png", 1024, "image/png"), imageField, limits());
    expect(r.ok).toBe(true);
  });

  it("rejects empty files", () => {
    const r = validateAttachment(file("blank.png", 0, "image/png"), imageField, limits());
    expect(r.ok).toBe(false);
    expect(r.error).toMatch(/empty/i);
  });

  it("rejects oversized files", () => {
    const r = validateAttachment(
      file("big.png", 100 * 1024 * 1024, "image/png"),
      imageField,
      limits({ max_file_size: 50 * 1024 * 1024 }),
    );
    expect(r.ok).toBe(false);
    expect(r.error).toMatch(/too large/i);
  });

  it("rejects MIME outside the field's allowlist", () => {
    const r = validateAttachment(file("bad.exe", 100, "application/x-msdownload"), imageField, limits());
    expect(r.ok).toBe(false);
    expect(r.error).toMatch(/not allowed/i);
  });

  it("holds an image field to the types a model reads, whatever its accept_mime widens to (#4556)", () => {
    const wide: AttachmentField = { name: "photo", type: "image", accept_mime: ["image/*"] };
    for (const [name, type] of [
      ["IMG_0001.HEIC", "image/heic"],
      ["scan.tiff", "image/tiff"],
      ["logo.svg", "image/svg+xml"],
    ] as Array<[string, string]>) {
      const r = validateAttachment(file(name, 100, type), wide, limits());
      expect(r.ok).toBe(false);
      expect(r.error).toMatch(/not an image a model reads/);
    }
    expect(validateAttachment(file("logo.png", 100, "image/png"), wide, limits())).toEqual({ ok: true });
  });

  it("accepts when server allowlist is more permissive than field", () => {
    const f: AttachmentField = { name: "doc", type: "file", accept_mime: ["application/pdf"] };
    const r = validateAttachment(file("spec.pdf", 100, "application/pdf"), f, limits());
    expect(r.ok).toBe(true);
  });

  // The server judges the type it SNIFFS; file.type is the browser's guess
  // from the extension. The allowlist is the server's call, never compared
  // with that guess here (#4556).
  describe("leaves the server's allowlist to the server", () => {
    const sniffedVocabulary = limits({ allowed_mime: ["application/zip", "text/plain"] });
    const untyped: AttachmentField = { name: "doc", type: "file" };
    const docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document";

    it("accepts a .docx, which the server names from its bytes", () => {
      const r = validateAttachment(file("spec.docx", 100, docx), untyped, sniffedVocabulary);
      expect(r).toEqual({ ok: true });
    });

    it("accepts source and config files the browser types its own way", () => {
      const cases: Array<[string, string]> = [
        ["tool.py", "text/x-python"],
        ["config.yaml", "application/x-yaml"],
        ["run.sh", "application/x-shellscript"],
      ];
      for (const [name, type] of cases) {
        expect(validateAttachment(file(name, 100, type), untyped, sniffedVocabulary)).toEqual({ ok: true });
      }
    });

    it("accepts a file the browser gives no type", () => {
      const r = validateAttachment(file("notes.log", 100, ""), untyped, sniffedVocabulary);
      expect(r).toEqual({ ok: true });
    });

    it("accepts what the author declared even where the server's list differs", () => {
      const f: AttachmentField = { name: "doc", type: "file", accept_mime: ["video/mp4"] };
      const r = validateAttachment(file("clip.mp4", 100, "video/mp4"), f, sniffedVocabulary);
      expect(r).toEqual({ ok: true });
    });

    it("still holds the author's own declaration", () => {
      const f: AttachmentField = { name: "doc", type: "file", accept_mime: ["application/pdf"] };
      const r = validateAttachment(file("spec.docx", 100, docx), f, sniffedVocabulary);
      expect(r.ok).toBe(false);
      expect(r.error).toMatch(/not allowed \(expected application\/pdf\)/);
    });
  });
});

describe("totalSize", () => {
  it("sums sizes of selected attachments", () => {
    const a = { file: file("a.bin", 100, "text/plain") };
    const b = { file: file("b.bin", 200, "text/plain") };
    expect(totalSize({ a, b })).toBe(300);
  });
  it("ignores undefined entries", () => {
    expect(totalSize({ a: undefined })).toBe(0);
  });
});
