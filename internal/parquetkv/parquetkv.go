// Package parquetkv sets key-value metadata in an existing Parquet file by
// rewriting only its footer. The data pages stay where they are, so the
// cost does not depend on the size of the file.
//
// A Parquet file ends with the footer (a Thrift compact encoded
// FileMetaData), its length as 4 bytes little endian, and "PAR1". Column
// chunk offsets in the footer count from the start of the file, so a new
// footer can replace the old one at the same offset. Only field 5,
// key_value_metadata, is decoded; every other field is copied byte for
// byte.
package parquetkv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// KeyValue is one entry of a Parquet file's key-value metadata.
type KeyValue struct {
	Key   string
	Value string
}

const (
	magic          = "PAR1"
	encryptedMagic = "PARE"
	// trailerLen is the footer length (4 bytes) plus the magic.
	trailerLen = 8
	// kvField is the id of key_value_metadata in FileMetaData.
	kvField = 5
)

// ErrDamaged marks an error from Set after which the file may be left
// without a valid footer: the write failed and the old footer could not be
// put back. Test with errors.Is.
var ErrDamaged = errors.New("file left without a valid footer")

// file is the part of *os.File that set uses, so tests can make writes fail.
type file interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Stat() (os.FileInfo, error)
}

// Set writes pairs into the key-value metadata of the Parquet file at path.
// Errors from opening the file name it; the others do not.
// Existing entries with other keys are kept in their order; an entry with
// the key of a pair is replaced.
//
// The file is changed in place. When the write fails (a full disk), Set
// puts the old footer back and the file stays as it was; only when that
// fails too does the error match ErrDamaged. A crash or kill during the
// write can still leave the file without a valid footer.
func Set(path string, pairs []KeyValue) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := set(f, pairs); err != nil {
		// The error of set is the one worth reporting; Close of a file
		// that failed to read or write adds nothing.
		_ = f.Close()
		return err
	}
	return f.Close()
}

func set(f file, pairs []KeyValue) error {
	footer, footerStart, err := readFooter(f)
	if err != nil {
		return err
	}
	fields, err := splitFields(footer)
	if err != nil {
		return fmt.Errorf("parse footer: %w", err)
	}
	merged, err := mergeKV(fields, pairs)
	if err != nil {
		return fmt.Errorf("parse key-value metadata: %w", err)
	}
	oldTail := tailOf(footer)
	newTail := tailOf(joinFields(fields, merged))

	if err := reserve(f, footerStart, len(oldTail), len(newTail)); err != nil {
		return err
	}
	err = writeTail(f, footerStart, newTail)
	if err == nil {
		return nil
	}
	if rerr := writeTail(f, footerStart, oldTail); rerr != nil {
		return fmt.Errorf("%w: %v; putting the old footer back: %v", ErrDamaged, err, rerr)
	}
	return fmt.Errorf("%w (old footer put back)", err)
}

// tailOf returns footer followed by its length and the magic: the bytes
// from the footer's offset to the end of the file.
func tailOf(footer []byte) []byte {
	tail := make([]byte, 0, len(footer)+trailerLen)
	tail = append(tail, footer...)
	tail = binary.LittleEndian.AppendUint32(tail, uint32(len(footer)))
	return append(tail, magic...)
}

// reserve makes the file long enough for the new tail before the old one is
// overwritten, by writing zeros past its end: a full disk then fails here,
// while the old footer is still intact. On error the file is cut back to
// its old length.
func reserve(f file, footerStart int64, oldLen, newLen int) error {
	if newLen <= oldLen {
		return nil
	}
	end := footerStart + int64(oldLen)
	_, err := f.WriteAt(make([]byte, newLen-oldLen), end)
	if err == nil {
		return nil
	}
	if terr := f.Truncate(end); terr != nil {
		return fmt.Errorf("%w: %v; cutting the file back: %v", ErrDamaged, err, terr)
	}
	return err
}

// writeTail writes tail at footerStart and ends the file after it: the new
// footer can be shorter than the old one.
func writeTail(f file, footerStart int64, tail []byte) error {
	if _, err := f.WriteAt(tail, footerStart); err != nil {
		return err
	}
	if err := f.Truncate(footerStart + int64(len(tail))); err != nil {
		return err
	}
	return f.Sync()
}

// readFooter returns the footer bytes and the offset where they start.
func readFooter(f file) ([]byte, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := info.Size()
	if size < int64(len(magic)+trailerLen) {
		return nil, 0, errors.New("too small for a Parquet file")
	}
	trailer := make([]byte, trailerLen)
	if _, err := f.ReadAt(trailer, size-trailerLen); err != nil {
		return nil, 0, err
	}
	switch string(trailer[4:]) {
	case magic:
	case encryptedMagic:
		return nil, 0, errors.New("encrypted Parquet footer, not changed")
	default:
		return nil, 0, errors.New("not a Parquet file (no PAR1 at the end)")
	}
	footerLen := int64(binary.LittleEndian.Uint32(trailer))
	footerStart := size - trailerLen - footerLen
	if footerStart < int64(len(magic)) {
		return nil, 0, errors.New("footer length larger than the file")
	}
	footer := make([]byte, footerLen)
	if _, err := f.ReadAt(footer, footerStart); err != nil {
		return nil, 0, err
	}
	return footer, footerStart, nil
}

// field is one top-level field of FileMetaData: its id, its compact type
// and its encoded value. A boolean field has its value in the type and an
// empty value.
type field struct {
	id    int16
	typ   byte
	value []byte
}

// splitFields cuts the top-level fields out of an encoded struct.
func splitFields(b []byte) ([]field, error) {
	r := &reader{b: b}
	var fields []field
	var lastID int16
	for {
		id, typ, err := r.fieldHeader(lastID)
		if err != nil {
			return nil, err
		}
		if typ == typeStop {
			break
		}
		start := r.pos
		if err := r.skip(typ, 0); err != nil {
			return nil, err
		}
		fields = append(fields, field{id: id, typ: typ, value: b[start:r.pos]})
		lastID = id
	}
	if r.pos != len(b) {
		return nil, fmt.Errorf("%d bytes after the end of the footer", len(b)-r.pos)
	}
	return fields, nil
}

// entry is one encoded KeyValue struct and its key.
type entry struct {
	key string
	raw []byte
}

// mergeKV decodes key_value_metadata from fields, if it is there, and
// returns its entries with pairs applied: entries with other keys keep their
// bytes and order, pairs come last.
func mergeKV(fields []field, pairs []KeyValue) ([]entry, error) {
	var existing []entry
	for _, f := range fields {
		if f.id != kvField {
			continue
		}
		if f.typ != typeList {
			return nil, fmt.Errorf("field 5 has type %d, not a list", f.typ)
		}
		var err error
		if existing, err = decodeKVList(f.value); err != nil {
			return nil, err
		}
	}
	out := make([]entry, 0, len(existing)+len(pairs))
	for _, e := range existing {
		replaced := slices.ContainsFunc(pairs, func(p KeyValue) bool { return p.Key == e.key })
		if !replaced {
			out = append(out, e)
		}
	}
	for _, p := range pairs {
		out = append(out, entry{key: p.Key, raw: encodeKeyValue(p)})
	}
	return out, nil
}

// joinFields encodes FileMetaData again with key_value_metadata set to
// entries.
func joinFields(fields []field, entries []entry) []byte {
	out := make([]field, 0, len(fields)+1)
	for _, f := range fields {
		if f.id != kvField {
			out = append(out, f)
		}
	}
	out = append(out, field{id: kvField, typ: typeList, value: encodeKVList(entries)})
	slices.SortStableFunc(out, func(a, b field) int { return int(a.id) - int(b.id) })

	var buf bytes.Buffer
	var lastID int16
	for _, f := range out {
		writeFieldHeader(&buf, f.id, lastID, f.typ)
		buf.Write(f.value)
		lastID = f.id
	}
	buf.WriteByte(typeStop)
	return buf.Bytes()
}

// decodeKVList reads a list<KeyValue>.
func decodeKVList(b []byte) ([]entry, error) {
	r := &reader{b: b}
	size, elemType, err := r.listHeader()
	if err != nil {
		return nil, err
	}
	if size > 0 && elemType != typeStruct {
		return nil, fmt.Errorf("list of type %d, not of structs", elemType)
	}
	out := make([]entry, 0, size)
	for range size {
		key, raw, err := r.keyValueEntry()
		if err != nil {
			return nil, err
		}
		out = append(out, entry{key: key, raw: raw})
	}
	return out, nil
}

func encodeKVList(entries []entry) []byte {
	var buf bytes.Buffer
	if len(entries) < 15 {
		buf.WriteByte(byte(len(entries))<<4 | typeStruct)
	} else {
		buf.WriteByte(0xf0 | typeStruct)
		writeVarint(&buf, uint64(len(entries)))
	}
	for _, e := range entries {
		buf.Write(e.raw)
	}
	return buf.Bytes()
}

// encodeKeyValue encodes a KeyValue struct: key is field 1, value field 2.
func encodeKeyValue(kv KeyValue) []byte {
	var buf bytes.Buffer
	writeFieldHeader(&buf, 1, 0, typeBinary)
	writeBinary(&buf, kv.Key)
	writeFieldHeader(&buf, 2, 1, typeBinary)
	writeBinary(&buf, kv.Value)
	buf.WriteByte(typeStop)
	return buf.Bytes()
}
