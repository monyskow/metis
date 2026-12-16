package parquetkv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// errShort reports data that ends inside a value.
var errShort = io.ErrUnexpectedEOF

// Types of the Thrift compact protocol, as they appear in field and
// element headers.
const (
	typeStop      = 0
	typeBoolTrue  = 1
	typeBoolFalse = 2
	typeByte      = 3
	typeI16       = 4
	typeI32       = 5
	typeI64       = 6
	typeDouble    = 7
	typeBinary    = 8
	typeList      = 9
	typeSet       = 10
	typeMap       = 11
	typeStruct    = 12
)

// maxDepth bounds nesting while skipping, so a corrupt footer cannot
// recurse without end.
const maxDepth = 64

// reader decodes Thrift compact data from b.
type reader struct {
	b   []byte
	pos int
}

func (r *reader) byte() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, errShort
	}
	c := r.b[r.pos]
	r.pos++
	return c, nil
}

func (r *reader) varint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.pos:])
	if n <= 0 {
		return 0, fmt.Errorf("bad varint at byte %d", r.pos)
	}
	r.pos += n
	return v, nil
}

func (r *reader) advance(n uint64) error {
	if n > uint64(len(r.b)-r.pos) {
		return errShort
	}
	r.pos += int(n)
	return nil
}

func (r *reader) binary() ([]byte, error) {
	n, err := r.varint()
	if err != nil {
		return nil, err
	}
	start := r.pos
	if err := r.advance(n); err != nil {
		return nil, err
	}
	return r.b[start:r.pos], nil
}

// fieldHeader reads a field header. The id is a delta to lastID in the high
// nibble, or, when that is 0, a zigzag varint after the header byte.
func (r *reader) fieldHeader(lastID int16) (int16, byte, error) {
	h, err := r.byte()
	if err != nil {
		return 0, 0, err
	}
	typ := h & 0x0f
	if typ == typeStop {
		return 0, typeStop, nil
	}
	if delta := int16(h >> 4); delta != 0 {
		return lastID + delta, typ, nil
	}
	v, err := r.varint()
	if err != nil {
		return 0, 0, err
	}
	return int16(zigzag(v)), typ, nil
}

// listHeader reads the header of a list or set: the size in the high
// nibble, or 15 and a varint after it.
func (r *reader) listHeader() (int, byte, error) {
	h, err := r.byte()
	if err != nil {
		return 0, 0, err
	}
	size := uint64(h >> 4)
	if size == 15 {
		if size, err = r.varint(); err != nil {
			return 0, 0, err
		}
	}
	// Every element takes at least one byte, so a larger size is corrupt.
	if size > uint64(len(r.b)-r.pos) {
		return 0, 0, errShort
	}
	return int(size), h & 0x0f, nil
}

// skip moves past one value of type typ.
func (r *reader) skip(typ byte, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("nesting deeper than %d", maxDepth)
	}
	switch typ {
	case typeBoolTrue, typeBoolFalse:
		return nil // a struct field's value is in its type
	case typeByte:
		return r.advance(1)
	case typeI16, typeI32, typeI64:
		_, err := r.varint()
		return err
	case typeDouble:
		return r.advance(8)
	case typeBinary:
		_, err := r.binary()
		return err
	case typeList, typeSet:
		return r.skipList(depth)
	case typeMap:
		return r.skipMap(depth)
	case typeStruct:
		return r.skipStruct(depth)
	}
	return fmt.Errorf("unknown type %d at byte %d", typ, r.pos)
}

func (r *reader) skipList(depth int) error {
	size, elemType, err := r.listHeader()
	if err != nil {
		return err
	}
	for range size {
		// A boolean element is a whole byte, unlike a boolean field.
		if elemType == typeBoolTrue || elemType == typeBoolFalse {
			err = r.advance(1)
		} else {
			err = r.skip(elemType, depth+1)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *reader) skipMap(depth int) error {
	size, err := r.varint()
	if err != nil || size == 0 {
		return err
	}
	types, err := r.byte()
	if err != nil {
		return err
	}
	for range size {
		if err := r.skipElem(types>>4, depth+1); err != nil {
			return err
		}
		if err := r.skipElem(types&0x0f, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// skipElem skips a map key or value, where a boolean is a whole byte.
func (r *reader) skipElem(typ byte, depth int) error {
	if typ == typeBoolTrue || typ == typeBoolFalse {
		return r.advance(1)
	}
	return r.skip(typ, depth)
}

func (r *reader) skipStruct(depth int) error {
	var lastID int16
	for {
		id, typ, err := r.fieldHeader(lastID)
		if err != nil {
			return err
		}
		if typ == typeStop {
			return nil
		}
		if err := r.skip(typ, depth+1); err != nil {
			return err
		}
		lastID = id
	}
}

// keyValueEntry reads one KeyValue struct and returns its key and its
// encoded bytes, so an entry metis keeps is written back unchanged.
func (r *reader) keyValueEntry() (key string, raw []byte, err error) {
	start := r.pos
	var lastID int16
	for {
		id, typ, err := r.fieldHeader(lastID)
		if err != nil {
			return "", nil, err
		}
		if typ == typeStop {
			return key, r.b[start:r.pos], nil
		}
		if id == 1 && typ == typeBinary {
			b, err := r.binary()
			if err != nil {
				return "", nil, err
			}
			key = string(b)
		} else if err := r.skip(typ, 1); err != nil {
			return "", nil, err
		}
		lastID = id
	}
}

func writeFieldHeader(buf *bytes.Buffer, id, lastID int16, typ byte) {
	if delta := id - lastID; delta > 0 && delta <= 15 {
		buf.WriteByte(byte(delta)<<4 | typ)
		return
	}
	buf.WriteByte(typ)
	writeVarint(buf, uint64(uint16((id<<1)^(id>>15))))
}

func writeVarint(buf *bytes.Buffer, v uint64) {
	buf.Write(binary.AppendUvarint(nil, v))
}

func writeBinary(buf *bytes.Buffer, s string) {
	writeVarint(buf, uint64(len(s)))
	buf.WriteString(s)
}

func zigzag(v uint64) int64 {
	return int64(v>>1) ^ -int64(v&1)
}
