import type { GatewayCallable } from "@/api/llmGateway";

// What a person copies to use a key. None of it holds the key: a command asks for
// it without showing it, and keeps it in a file of its own.

/** quoted is one word of a shell, whatever it holds. */
const quoted = (s: string): string => `'${s.replace(/'/g, "'\\''")}'`;

/** curlExample is a first call, for a shell. */
export function curlExample(baseURL: string, model: string): string {
  return [
    "read -rs LLM_GATEWAY_KEY   # paste the key, then Enter",
    `curl ${quoted(`${baseURL}/chat/completions`)} \\`,
    '  -H "Authorization: Bearer $LLM_GATEWAY_KEY" \\',
    '  -H "Content-Type: application/json" \\',
    `  -d ${quoted(JSON.stringify({ model, max_tokens: 200, messages: [{ role: "user", content: "Hello" }] }))}`,
  ].join("\n");
}

const OPENCODE = "~/.config/opencode";

export const OPENCODE_CONFIG = `${OPENCODE}/opencode.json`;

/**
 * opencodeKey keeps the key where the configuration reads it, for its owner alone: a
 * file that is there already is replaced, never written into, whatever it lets others
 * read or points to. It stays as it is until the new one is whole.
 */
export const opencodeKey = (): string =>
  // Without the prompt option of read, which zsh gives another meaning.
  `(umask 077; mkdir -p ${OPENCODE}; cd ${OPENCODE} && printf "Paste the key, then Enter: " && read -rs key && [ -n "$key" ] && rm -f llm-gateway.new && printf %s "$key" > llm-gateway.new && mv -f llm-gateway.new llm-gateway.key)`;

/** opencodeConfig declares the gateway and every model of it to opencode 2. */
export function opencodeConfig(baseURL: string, models: GatewayCallable[]): string {
  const provider = {
    name: "LLM gateway",
    package: "@opencode/ai/providers/openai-compatible",
    settings: { baseURL, apiKey: `{file:${OPENCODE}/llm-gateway.key}` },
    models: Object.fromEntries(
      models.map((m) => [
        m.name,
        {
          modelID: m.name,
          capabilities: { tools: true, input: m.images ? ["text", "image"] : ["text"], output: ["text"] },
          limit: { context: m.window, output: m.max_output },
        },
      ]),
    ),
  };
  const first = models[0] ? { model: `llm-gateway/${models[0].name}` } : {};
  const config = { $schema: "https://opencode.ai/config.json", ...first, providers: { "llm-gateway": provider } };
  // Each list on one line. No line ends inside a string of JSON, so none is touched.
  return JSON.stringify(config, null, 2).replace(/\[\n([^\]]*)\n\s*\]/g, (_, list: string) => `[${list.trim().replace(/\n\s*/g, " ")}]`);
}
