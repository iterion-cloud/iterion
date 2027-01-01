// The rights of the two MongoDB users of the LLM gateway (ADR-196, decision 9).
//
//   mongosh "$ADMIN_URI" --eval 'const gatewayDb = "iterion_llm_gateway"' scripts/llm-gateway-roles.js
//
// Then one user per role, both in the admin database: the gateway's address is
// ITERION_LLM_GATEWAY_MONGO_URI, the iterion server's is
// ITERION_LLM_GATEWAY_ADMIN_MONGO_URI. Run it again after an upgrade.
// scripts/tests/llm-gateway-roles.sh proves that each role is enough, and that
// the gateway's cannot issue a key nor read another database.

const on = (collection, ...actions) => ({ resource: { db: gatewayDb, collection }, actions });

const roles = {
  // It serves the calls: it reads what the administration wrote, and writes what
  // they cost and the targets it takes out of service.
  iterionLlmGateway: [
    on("gateway_holders", "find", "update", "createIndex"),
    on("gateway_attempts", "find", "insert", "update", "remove", "createIndex"),
    on("gateway_probe", "find", "insert", "update"),
    on("gateway_settings", "find", "insert", "update"),
    on("gateway_providers", "find"),
    on("gateway_models", "find"),
    on("gateway_keys", "find"),
    on("gateway_suspensions", "find", "insert", "update"),
    // How long the set takes to replace its primary, before one that is alone is
    // trusted (decision 6).
    { resource: { cluster: true }, actions: ["replSetGetConfig"] },
  ],
  // The iterion server administers it. It settles forgotten calls when it purges
  // an organization.
  iterionLlmGatewayAdmin: [
    on("gateway_holders", "find", "insert", "update", "remove", "createIndex"),
    on("gateway_attempts", "find", "update", "remove", "createIndex"),
    on("gateway_probe", "find", "insert", "update"),
    on("gateway_settings", "find", "insert", "update"),
    on("gateway_providers", "find", "insert", "update"),
    on("gateway_models", "find", "insert", "update"),
    on("gateway_keys", "find", "insert", "update", "remove", "createIndex"),
    on("gateway_suspensions", "find", "remove"),
    on("gateway_certifications", "find", "insert", "update"),
    on("gateway_rate", "find", "insert", "update"),
    // It adds up the calls by day, from the records of gateway_attempts.
    on("gateway_usage", "find", "insert", "update", "remove", "createIndex"),
    on("gateway_usage_counts", "find", "insert", "update"),
    on("gateway_usage_trials", "find", "insert", "update", "remove"),
  ],
};

// A role on a cluster-wide action lives in admin.
const admin = db.getSiblingDB("admin");
for (const [role, privileges] of Object.entries(roles)) {
  const command = admin.getRole(role) ? "updateRole" : "createRole";
  const done = admin.runCommand({ [command]: role, privileges, roles: [] });
  if (!done.ok) throw new Error(`${command} ${role}: ${done.errmsg}`);
  print(`${command} ${role}`);
}
