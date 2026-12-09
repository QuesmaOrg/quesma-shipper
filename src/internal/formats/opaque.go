package formats

import "bytes"

// OpaqueKind names a payload text scanners cannot see into by its magic header: a compressed
// stream or SQLite database. Returns "" for non-opaque bytes.
func OpaqueKind(payload []byte) string {
	switch {
	case bytes.HasPrefix(payload, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		return "zstd"
	case bytes.HasPrefix(payload, []byte{0x1f, 0x8b}):
		return "gzip"
	case bytes.HasPrefix(payload, []byte("PK\x03\x04")), bytes.HasPrefix(payload, []byte("PK\x05\x06")),
		bytes.HasPrefix(payload, []byte("PK\x07\x08")):
		return "zip"
	case isBzip2(payload):
		return "bzip2"
	case bytes.HasPrefix(payload, []byte("\xfd7zXZ\x00")):
		return "xz"
	case bytes.HasPrefix(payload, []byte("SQLite format 3\x00")):
		return "sqlite"
	}
	return ""
}

// isBzip2 requires the block or end-of-stream magic after "BZh<level>", so text that merely
// starts with "BZh" is not refused.
func isBzip2(p []byte) bool {
	if len(p) < 10 || !bytes.HasPrefix(p, []byte("BZh")) || p[3] < '1' || p[3] > '9' {
		return false
	}
	return bytes.Equal(p[4:10], []byte("\x31\x41\x59\x26\x53\x59")) ||
		bytes.Equal(p[4:10], []byte("\x17\x72\x45\x38\x50\x90"))
}
