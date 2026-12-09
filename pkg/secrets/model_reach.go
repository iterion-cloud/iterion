package secrets

// ModelReachCredentialNames are the workflow secrets a bot declares to read
// or act beyond its repository with a forge, tracker or registry
// credential: the org-wide Dependabot alerts map (dependabot_tokens, the
// forge package's SecurityReadSecretName), an issue tracker's token, a
// package registry's. The server refuses each of them to a run whose
// workflow holds a node a model drives (ir.Workflow.UsesLLM): such a node
// may hold a shell, and a shell reads every secret the run mounts.
var ModelReachCredentialNames = []string{"dependabot_tokens", "tracker_token", "registry_token"}
