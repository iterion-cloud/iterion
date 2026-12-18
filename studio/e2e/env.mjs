// Host environment variables that would change backend detection or carry a
// provider credential into a throwaway server or run. The studio e2e suite
// promises no LLM credential and no network: the iterion server and CLI
// children are built through scrubbedEnv so a developer's or agent's
// provider keys cannot flip a backend available on one host and leave it
// disabled on another (docs/agents/testing/testing.md).
const PROVIDER_ENV_VARS = [
  "ANTHROPIC_API_KEY",
  "ANTHROPIC_AUTH_TOKEN",
  "ANTHROPIC_BASE_URL",
  "ZAI_API_KEY",
  "MOONSHOT_API_KEY",
  "MOONSHOT_BASE_URL",
  "OPENAI_API_KEY",
  "OPENAI_BASE_URL",
  "XAI_API_KEY",
  "XAI_BASE_URL",
  "AZURE_OPENAI_API_KEY",
  "AZURE_OPENAI_ENDPOINT",
  "AWS_REGION",
  "AWS_DEFAULT_REGION",
  "AWS_ACCESS_KEY_ID",
  "AWS_SECRET_ACCESS_KEY",
  "AWS_SESSION_TOKEN",
  "AWS_PROFILE",
  "GOOGLE_CLOUD_PROJECT",
  "GOOGLE_APPLICATION_CREDENTIALS",
  "OPENAI_COMPATIBLE_BASE_URL",
  "OPENAI_COMPATIBLE_API_KEY",
  "ITERION_OPENAI_USE_OAUTH",
  "ITERION_BACKEND_PREFERENCE",
  "CLAUDE_CONFIG_DIR",
  "CODEX_HOME",
  "PI_CODING_AGENT_DIR",
  "ITERION_PI_BIN",
  "ITERION_PI_AGENT_DIR",
  "ITERION_OPENCODE_BIN",
  "XDG_DATA_HOME",
];

/** Copy of base with the provider credentials and detection inputs above removed. */
export function scrubbedEnv(base = process.env) {
  const env = { ...base };
  for (const name of PROVIDER_ENV_VARS) delete env[name];
  return env;
}
