//go:build iterion_exact

package queue

// MaxSchemaVersion is the newest wire version this build's consumer accepts.
// Under the iterion_exact tag, which only the qualification lane compiles
// (task test:exact), it is ExactSchemaVersion: the consumer reads an Exact
// run's message exactly (DecodeRunMessage). The producer still emits
// SchemaVersion: the emission of ExactSchemaVersion ships with the switch.
const MaxSchemaVersion = ExactSchemaVersion
