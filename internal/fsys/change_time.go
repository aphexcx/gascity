package fsys

import (
	"os"
	"reflect"
)

// ChangeTimeNanos returns the inode-change time (ctime) of info in nanoseconds
// since the epoch. Every write, chmod, rename or link-count change moves it, and
// no standard syscall lets userspace set it back, so it catches the edits that
// preserve both size and mtime (cp -p, rsync --times).
//
// It is read via reflection so one function serves a real *syscall.Stat_t,
// whose ctime field is Ctim on Linux and Ctimespec on Darwin and the BSDs (each
// a Sec/Nsec timespec), and the Fake filesystem's flat Ctime field. ok is false
// when info.Sys() exposes none of these shapes, which is the case on Windows:
// os.FileInfo carries no change time there.
func ChangeTimeNanos(info os.FileInfo) (nanos int64, ok bool) {
	stat := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if !stat.IsValid() || stat.Kind() != reflect.Struct {
		return 0, false
	}
	for _, name := range []string{"Ctim", "Ctimespec"} {
		if field := stat.FieldByName(name); field.IsValid() {
			if nanos, ok := timespecToNanos(field); ok {
				return nanos, true
			}
		}
	}
	if field := stat.FieldByName("Ctime"); field.IsValid() {
		if nanos, ok := signedFieldValue(field); ok {
			return nanos, true
		}
	}
	return 0, false
}

func timespecToNanos(v reflect.Value) (int64, bool) {
	if v.Kind() != reflect.Struct {
		return 0, false
	}
	sec, ok := signedFieldValue(v.FieldByName("Sec"))
	if !ok {
		return 0, false
	}
	nsec, ok := signedFieldValue(v.FieldByName("Nsec"))
	if !ok {
		return 0, false
	}
	return sec*1e9 + nsec, true
}

func signedFieldValue(v reflect.Value) (int64, bool) {
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), true
	default:
		return 0, false
	}
}
