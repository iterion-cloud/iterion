package oidc

// DeploymentSlugs are the slugs of the deployment-level connectors this
// binary compiles: Google, GitHub and the generic "sso" connector. A
// process without their configuration (the migration job) still knows
// them, so every one of them carries a provider trust record.
func DeploymentSlugs() []string { return []string{"github", "google", GenericSlug} }

// GenericSlug is the slug of the deployment's generic connector.
const GenericSlug = "sso"
