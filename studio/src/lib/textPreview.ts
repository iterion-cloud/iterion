// Which inbound attachments a human gate can render inline as text.
// Images / audio / video stay on the media path; everything else that
// is a document or structured payload used to collapse to "Download".

export type TextPreviewKind = "json" | "markdown" | "text";

const JSON_EXTS = new Set(["json", "jsonl", "ndjson"]);
const MARKDOWN_EXTS = new Set(["md", "mdx", "markdown"]);
const TEXT_EXTS = new Set(["yml", "yaml", "txt", "csv", "tsv", "toml", "log"]);

// Keep in lockstep with mimesniff.IsActive (pkg/mimesniff/mimesniff.go),
// which also counts every +xml type. The attachment route serves those
// types as a download, never inline, and a tool's declaration of one is
// stored as application/octet-stream. Matching by extension or the
// catch-all text/* prefix must not undo that.
const ACTIVE_MIMES = new Set([
  "text/html",
  "application/xhtml+xml",
  "image/svg+xml",
  "text/xml",
  "application/xml",
  "text/javascript",
  "application/javascript",
  "application/x-javascript",
]);
const ACTIVE_EXTS = new Set(["html", "htm", "xhtml", "svg", "xml", "js", "mjs", "cjs"]);

function extension(filename: string): string {
  const base = filename.slice(Math.max(filename.lastIndexOf("/"), filename.lastIndexOf("\\")) + 1);
  const dot = base.lastIndexOf(".");
  if (dot <= 0) return "";
  return base.slice(dot + 1).toLowerCase();
}

function mimeType(mime: string): string {
  const [type] = mime.toLowerCase().split(";");
  return (type ?? "").trim();
}

/** How to render an attachment, or null when it is not inline-text. */
export function textPreviewKind(mime: string, filename = ""): TextPreviewKind | null {
  const m = mimeType(mime);
  const ext = extension(filename);

  if (ACTIVE_MIMES.has(m) || m.endsWith("+xml") || ACTIVE_EXTS.has(ext)) return null;

  if (m === "application/json" || JSON_EXTS.has(ext)) return "json";
  if (m === "text/markdown" || m === "text/x-markdown" || MARKDOWN_EXTS.has(ext)) {
    return "markdown";
  }
  if (
    m.startsWith("text/") ||
    m === "application/yaml" ||
    m === "application/x-yaml" ||
    m === "application/toml" ||
    TEXT_EXTS.has(ext)
  ) {
    return "text";
  }
  return null;
}

/** Pretty-print JSON when the body is valid; otherwise leave it raw. */
export function prettyJSON(raw: string): string {
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}
