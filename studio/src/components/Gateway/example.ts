/**
 * example is a first call, for a shell. It reads the key without showing it: the
 * secret is in no command line, and never in what is copied here.
 */
export function example(baseURL: string, model: string): string {
  return [
    "read -rs LLM_GATEWAY_KEY   # paste the key, then Enter",
    `curl ${baseURL}/chat/completions \\`,
    '  -H "Authorization: Bearer $LLM_GATEWAY_KEY" \\',
    '  -H "Content-Type: application/json" \\',
    `  -d '${JSON.stringify({ model, max_tokens: 200, messages: [{ role: "user", content: "Hello" }] })}'`,
  ].join("\n");
}
