package runtime

import (
	"os"
	"reflect"
)

// hardLinked reports whether the file info describes a file with more than
// one name: the Nlink field of the platform's stat record (syscall.Stat_t on
// Unix, whose field type differs per platform), read by name so that one
// file compiles everywhere. A platform whose file info carries no link count
// (Windows) reports none.
func hardLinked(info os.FileInfo) bool {
	v := reflect.ValueOf(info.Sys())
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return false
	}
	n := v.FieldByName("Nlink")
	switch n.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return n.Uint() > 1
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return n.Int() > 1
	}
	return false
}
