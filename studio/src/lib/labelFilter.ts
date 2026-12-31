// GET repo-bots reports the effective filter. Enable omits an untouched
// list, sends [] to clear it and sends a non-empty list to replace it.
export function storedLabelFilter(
  integration?: { label_allowlist?: string[] | null } | null,
): string[] {
  return integration?.label_allowlist ?? [];
}

// Go's strings.TrimSpace follows Unicode White_Space. JavaScript trim()
// also removes U+FEFF and leaves U+0085, which changes wildcard matching.
function trimLabel(s: string): string {
  const space = /\p{White_Space}/u;
  let start = 0;
  let end = s.length;
  while (start < end && space.test(s.charAt(start))) start++;
  while (end > start && space.test(s.charAt(end - 1))) end--;
  return s.slice(start, end);
}

/** pkg/webhooks.MatchLabel treats a trimmed bare '*' as allowing any label. */
export function filtersIssueLabels(labels: string[]): boolean {
  return labels.length > 0 && !labels.some((label) => trimLabel(label) === "*");
}

/** Distinguish a stored label containing a comma from two separate labels. */
export function formatLabelFilter(labels: string[]): string {
  return labels
    .map((s) => (!s || trimLabel(s) !== s || /[,"\t\r\n\uFEFF]/.test(s) ? JSON.stringify(s) : s))
    .join(", ");
}

/** An edit that restores a known list releases it to the next server read.
 *  A cached value during a refetch (or after a failure) proves no equality. */
export function labelFilterChange(
  stored: string[] | undefined,
  shown: string[],
): string[] | undefined {
  const same = stored?.length === shown.length && stored.every((label, i) => label === shown[i]);
  return same ? undefined : shown;
}

/** Only the newly entered text is split, trimmed and deduplicated. A list
 *  set by API may deliberately contain commas, duplicates or blank entries. */
export function newLabelEntries(held: string[], raw: string): string[] {
  // MatchLabel takes suffixes by byte length. Patterns like *K and *K
  // must survive separately even though their lower-case spellings agree.
  const encoder = new TextEncoder();
  // Keep the boundaries of each code point. Lowercasing İ expands it
  // to two code points, while Go compares one rune at a time.
  const keyOf = (s: string) =>
    JSON.stringify([encoder.encode(s).length, Array.from(s, (c) => c.toLowerCase())]);
  const seen = new Set(held.map((s) => keyOf(trimLabel(s))));
  const additions: string[] = [];
  for (const part of raw.split(/[,\r\n\t]+/)) {
    const label = trimLabel(part);
    const key = keyOf(label);
    if (!label || seen.has(key)) continue;
    seen.add(key);
    additions.push(label);
  }
  return additions;
}
