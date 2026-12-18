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

// Dotenv switches and the engine-child marker are normalized, not merely
// removed. A test child runs with its cwd inside this checkout, where the CLI
// would otherwise walk up to the checkout root and auto-load the developer's
// gitignored `.env`, refilling the provider keys scrubbed above. The
// engine-child marker makes shouldLoadWorkspaceDotEnv skip that walk
// (cmd/iterion/main.go); removing the dotenv switches first keeps an inherited
// force hatch or endpoints opt-in from travelling with it.
const DOTENV_ENV_VARS = [
  "ITERION_ENGINE_CHILD",
  "ITERION_DOTENV_FORCE",
  "ITERION_DOTENV_ENDPOINTS",
];

/** Copy of base with the provider credentials and detection inputs above
 *  removed, carrying the engine-child marker so no checkout `.env` fills
 *  them back in. */
export function scrubbedEnv(base = process.env) {
  const env = { ...base };
  for (const name of PROVIDER_ENV_VARS) delete env[name];
  for (const name of DOTENV_ENV_VARS) delete env[name];
  env.ITERION_ENGINE_CHILD = "1";
  return env;
}
