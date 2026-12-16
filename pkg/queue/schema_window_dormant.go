//go:build !iterion_exact

package queue

// MaxSchemaVersion is the newest wire version this build's consumer accepts.
// In every build without the iterion_exact tag, every release build, it is
// SchemaVersion, the version the producer emits: an ExactSchemaVersion
// message is refused with ErrSchemaVersion before any of its fields is read,
// and parked like any version the build does not speak.
const MaxSchemaVersion = SchemaVersion
