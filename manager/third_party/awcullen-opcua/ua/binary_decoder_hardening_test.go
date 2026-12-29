package ua_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"runtime"
	"sync"
	"testing"

	"github.com/awcullen/opcua/ua"
)

type limitedEncodingContext struct {
	ua.EncodingContext
	maxString     int
	maxByteString int
	maxArray      int
}

func (c limitedEncodingContext) MaxStringLength() int     { return c.maxString }
func (c limitedEncodingContext) MaxByteStringLength() int { return c.maxByteString }
func (c limitedEncodingContext) MaxArrayLength() int      { return c.maxArray }

func TestBinaryDecoderRejectsHugeLengthsWithoutOOM(t *testing.T) {
	ec := ua.NewEncodingContext()

	t.Run("string exceeds max limit", func(t *testing.T) {
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(0x7fffffff))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var s string
		if err := dec.ReadString(&s); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("ReadString huge len err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("string exceeds remaining bytes", func(t *testing.T) {
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(100000))
		buf.Write([]byte("short"))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var s string
		if err := dec.ReadString(&s); err != ua.BadDecodingError {
			t.Fatalf("ReadString truncated len err = %v, want %v", err, ua.BadDecodingError)
		}
	})

	t.Run("bytestring exceeds max limit and remaining", func(t *testing.T) {
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(0x7fffffff))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var bs ua.ByteString
		if err := dec.ReadByteString(&bs); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("ReadByteString huge len err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}

		buf.Reset()
		_ = binary.Write(&buf, binary.LittleEndian, int32(500000))
		buf.Write([]byte{1, 2, 3, 4})
		dec = ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		if err := dec.ReadByteString(&bs); err != ua.BadDecodingError {
			t.Fatalf("ReadByteString truncated len err = %v, want %v", err, ua.BadDecodingError)
		}
	})

	t.Run("byte array exceeds limits", func(t *testing.T) {
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(0x7fffffff))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var ba []byte
		if err := dec.ReadByteArray(&ba); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("ReadByteArray huge len err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("int32 array exceeds limits and remaining", func(t *testing.T) {
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(0x40000000))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var arr []int32
		if err := dec.ReadInt32Array(&arr); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("ReadInt32Array huge len err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}

		buf.Reset()
		_ = binary.Write(&buf, binary.LittleEndian, int32(1000))
		buf.Write([]byte{1, 2, 3, 4})
		dec = ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		if err := dec.ReadInt32Array(&arr); err != ua.BadDecodingError {
			t.Fatalf("ReadInt32Array truncated len err = %v, want %v", err, ua.BadDecodingError)
		}
	})

	t.Run("reflect slice decoder exceeds limits and remaining", func(t *testing.T) {
		type sliceHolder struct {
			Items []uint32
		}
		var buf bytes.Buffer
		_ = binary.Write(&buf, binary.LittleEndian, int32(0x40000000))
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var h sliceHolder
		if err := dec.Decode(&h); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("Decode huge slice err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}

		buf.Reset()
		_ = binary.Write(&buf, binary.LittleEndian, int32(5000))
		buf.Write([]byte{1, 2, 3, 4})
		dec = ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		if err := dec.Decode(&h); err != ua.BadDecodingError {
			t.Fatalf("Decode truncated slice err = %v, want %v", err, ua.BadDecodingError)
		}
	})

	t.Run("extension object body length exceeds limit", func(t *testing.T) {
		var buf bytes.Buffer
		enc := ua.NewBinaryEncoder(&buf, ec)
		_ = enc.WriteExpandedNodeID(ua.NewExpandedNodeID(ua.NewNodeIDNumeric(0, 999999)))
		_ = enc.WriteByte(1) // binary body
		_ = enc.WriteInt32(0x7fffffff)
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var eo ua.ExtensionObject
		if err := dec.ReadExtensionObject(&eo); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("ReadExtensionObject huge body err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("custom encoding context limits", func(t *testing.T) {
		customEC := limitedEncodingContext{
			EncodingContext: ec,
			maxString:       8,
			maxByteString:   8,
			maxArray:        4,
		}
		var buf bytes.Buffer
		enc := ua.NewBinaryEncoder(&buf, customEC)
		_ = enc.WriteString("123456789")
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), customEC)
		var s string
		if err := dec.ReadString(&s); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("custom maxString err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}

		buf.Reset()
		enc = ua.NewBinaryEncoder(&buf, customEC)
		_ = enc.WriteString("12345678")
		dec = ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), customEC)
		if err := dec.ReadString(&s); err != nil || s != "12345678" {
			t.Fatalf("custom maxString valid = (%q, %v), want (\"12345678\", nil)", s, err)
		}
	})
}

func TestBinaryDecoderRejectsExcessiveRecursionDepth(t *testing.T) {
	ec := ua.NewEncodingContext()

	t.Run("nested Variant array exceeds max depth", func(t *testing.T) {
		var buf bytes.Buffer
		for i := 0; i < 70; i++ {
			// Variant encoding byte: 0x80 (array) | 24 (Variant) = 0x98, length = 1
			buf.WriteByte(0x80 | 24)
			_ = binary.Write(&buf, binary.LittleEndian, int32(1))
		}
		buf.WriteByte(0) // Null variant at leaf
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var v ua.Variant
		if err := dec.ReadVariant(&v); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("nested ReadVariant err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("nested DataValue in Variant exceeds max depth", func(t *testing.T) {
		var buf bytes.Buffer
		for i := 0; i < 40; i++ {
			// DataValue mask = 0x01 (HasValue), Variant type = 23 (DataValue)
			buf.WriteByte(0x01)
			buf.WriteByte(23)
		}
		buf.WriteByte(0x00) // Empty leaf DataValue
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
		var dv ua.DataValue
		if err := dec.ReadDataValue(&dv); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("nested ReadDataValue err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("nested DiagnosticInfo exceeds max depth", func(t *testing.T) {
		buf := bytes.Repeat([]byte{0x40}, 70) // 0x40 = HasInnerDiagnosticInfo
		buf = append(buf, 0x00)
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf), ec)
		var di ua.DiagnosticInfo
		if err := dec.ReadDiagnosticInfo(&di); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("nested ReadDiagnosticInfo err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})

	t.Run("moderate DiagnosticInfo nesting succeeds", func(t *testing.T) {
		buf := bytes.Repeat([]byte{0x40}, 5)
		buf = append(buf, 0x00)
		dec := ua.NewBinaryDecoder(bytes.NewReader(buf), ec)
		var di ua.DiagnosticInfo
		if err := dec.ReadDiagnosticInfo(&di); err != nil {
			t.Fatalf("moderate nested ReadDiagnosticInfo err = %v, want nil", err)
		}
		depth := 0
		for cur := &di; cur != nil; cur = cur.InnerDiagnosticInfo {
			depth++
		}
		if depth != 6 {
			t.Fatalf("decoded DiagnosticInfo depth = %d, want 6", depth)
		}
	})
}

func TestBinaryDecoderReadDiagnosticInfoNonNilSafety(t *testing.T) {
	ec := ua.NewEncodingContext()
	sym := int32(11)
	ns := int32(22)
	loc := int32(33)
	txt := int32(44)
	info := "extra diagnostic info"
	status := ua.BadInternalError
	innerSym := int32(55)
	innerInfo := "inner diagnostic"

	orig := ua.DiagnosticInfo{
		SymbolicID:      &sym,
		NamespaceURI:    &ns,
		Locale:          &loc,
		LocalizedText:   &txt,
		AdditionalInfo:  &info,
		InnerStatusCode: &status,
		InnerDiagnosticInfo: &ua.DiagnosticInfo{
			SymbolicID:     &innerSym,
			AdditionalInfo: &innerInfo,
		},
	}

	var buf bytes.Buffer
	enc := ua.NewBinaryEncoder(&buf, ec)
	if err := enc.WriteDiagnosticInfo(orig); err != nil {
		t.Fatalf("WriteDiagnosticInfo failed: %v", err)
	}

	dec := ua.NewBinaryDecoder(bytes.NewReader(buf.Bytes()), ec)
	var got ua.DiagnosticInfo
	if err := dec.ReadDiagnosticInfo(&got); err != nil {
		t.Fatalf("ReadDiagnosticInfo failed: %v", err)
	}
	if got.SymbolicID == nil || *got.SymbolicID != sym {
		t.Fatalf("SymbolicID = %v, want %d", got.SymbolicID, sym)
	}
	if got.NamespaceURI == nil || *got.NamespaceURI != ns {
		t.Fatalf("NamespaceURI = %v, want %d", got.NamespaceURI, ns)
	}
	if got.Locale == nil || *got.Locale != loc {
		t.Fatalf("Locale = %v, want %d", got.Locale, loc)
	}
	if got.LocalizedText == nil || *got.LocalizedText != txt {
		t.Fatalf("LocalizedText = %v, want %d", got.LocalizedText, txt)
	}
	if got.AdditionalInfo == nil || *got.AdditionalInfo != info {
		t.Fatalf("AdditionalInfo = %v, want %q", got.AdditionalInfo, info)
	}
	if got.InnerStatusCode == nil || *got.InnerStatusCode != status {
		t.Fatalf("InnerStatusCode = %v, want %v", got.InnerStatusCode, status)
	}
	if got.InnerDiagnosticInfo == nil || got.InnerDiagnosticInfo.SymbolicID == nil || *got.InnerDiagnosticInfo.SymbolicID != innerSym {
		t.Fatalf("InnerDiagnosticInfo.SymbolicID = %#v, want %d", got.InnerDiagnosticInfo, innerSym)
	}
	if got.InnerDiagnosticInfo.AdditionalInfo == nil || *got.InnerDiagnosticInfo.AdditionalInfo != innerInfo {
		t.Fatalf("InnerDiagnosticInfo.AdditionalInfo = %#v, want %q", got.InnerDiagnosticInfo, innerInfo)
	}
}

func encodeInt32MultiDimVariant(vals []int32, dims []int32) []byte {
	var buf bytes.Buffer
	// 0x80 (array) | 0x40 (dimensions) | 6 (Int32)
	buf.WriteByte(0x80 | 0x40 | 6)
	_ = binary.Write(&buf, binary.LittleEndian, int32(len(vals)))
	for _, v := range vals {
		_ = binary.Write(&buf, binary.LittleEndian, v)
	}
	_ = binary.Write(&buf, binary.LittleEndian, int32(len(dims)))
	for _, d := range dims {
		_ = binary.Write(&buf, binary.LittleEndian, d)
	}
	return buf.Bytes()
}

func TestBinaryDecoderMultiDimVariantValidation(t *testing.T) {
	ec := ua.NewEncodingContext()

	t.Run("valid 1D ArrayDimensions decodes cleanly", func(t *testing.T) {
		raw := encodeInt32MultiDimVariant([]int32{10, 20, 30}, []int32{3})
		dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
		var v ua.Variant
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("valid 1D ReadVariant err = %v", err)
		}
		arr, ok := v.([]int32)
		if !ok || len(arr) != 3 || arr[0] != 10 || arr[2] != 30 {
			t.Fatalf("decoded 1D array = %#v", v)
		}

		rawEmpty := encodeInt32MultiDimVariant([]int32{}, []int32{0})
		dec = ua.NewBinaryDecoder(bytes.NewReader(rawEmpty), ec)
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("valid empty 1D ReadVariant err = %v", err)
		}
		arr, ok = v.([]int32)
		if !ok || len(arr) != 0 {
			t.Fatalf("decoded empty 1D array = %#v", v)
		}
	})

	t.Run("valid empty 2D and 3D matrices with zero outer dim decode cleanly", func(t *testing.T) {
		raw2D := encodeInt32MultiDimVariant([]int32{}, []int32{0, 0})
		dec := ua.NewBinaryDecoder(bytes.NewReader(raw2D), ec)
		var v ua.Variant
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("empty 2D ReadVariant err = %v", err)
		}
		if mat, ok := v.([][]int32); !ok || len(mat) != 0 {
			t.Fatalf("decoded empty 2D matrix = %#v", v)
		}

		raw3D := encodeInt32MultiDimVariant([]int32{}, []int32{0, 0, 0})
		dec = ua.NewBinaryDecoder(bytes.NewReader(raw3D), ec)
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("empty 3D ReadVariant err = %v", err)
		}
		if cube, ok := v.([][][]int32); !ok || len(cube) != 0 {
			t.Fatalf("decoded empty 3D matrix = %#v", v)
		}
	})

	t.Run("valid 2D matrix decodes cleanly", func(t *testing.T) {
		raw := encodeInt32MultiDimVariant([]int32{1, 2, 3, 4, 5, 6}, []int32{2, 3})
		dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
		var v ua.Variant
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("valid 2D ReadVariant err = %v", err)
		}
		mat, ok := v.([][]int32)
		if !ok || len(mat) != 2 || len(mat[0]) != 3 || mat[1][2] != 6 {
			t.Fatalf("decoded 2D matrix = %#v", v)
		}
	})

	t.Run("valid 3D matrix decodes cleanly", func(t *testing.T) {
		raw := encodeInt32MultiDimVariant([]int32{1, 2, 3, 4, 5, 6, 7, 8}, []int32{2, 2, 2})
		dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
		var v ua.Variant
		if err := dec.ReadVariant(&v); err != nil {
			t.Fatalf("valid 3D ReadVariant err = %v", err)
		}
		cube, ok := v.([][][]int32)
		if !ok || len(cube) != 2 || len(cube[0]) != 2 || len(cube[0][0]) != 2 || cube[1][1][1] != 8 {
			t.Fatalf("decoded 3D matrix = %#v", v)
		}
	})

	invalidCases := []struct {
		name string
		vals []int32
		dims []int32
	}{
		{name: "1D length mismatch", vals: []int32{1, 2}, dims: []int32{3}},
		{name: "negative dimension", vals: []int32{1, 2, 3, 4}, dims: []int32{-2, -2}},
		{name: "product mismatch too large", vals: []int32{1, 2, 3}, dims: []int32{2, 3}},
		{name: "product mismatch too small", vals: []int32{1, 2, 3, 4, 5}, dims: []int32{2, 2}},
		{name: "overflow dimensions", vals: []int32{1}, dims: []int32{65536, 65536}},
		{name: "zero-product 2D allocation bomb", vals: []int32{}, dims: []int32{1048576, 0}},
		{name: "zero-product 3D allocation bomb within maxArrayLen", vals: []int32{}, dims: []int32{1000, 1000, 0}},
		{name: "zero-product 3D middle zero non-zero outer", vals: []int32{}, dims: []int32{5, 0, 5}},
		{name: "zero-product 3D allocation bomb", vals: []int32{}, dims: []int32{100000, 100000, 0}},
		{name: "unsupported 4D matrix", vals: []int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, dims: []int32{2, 2, 2, 2}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := encodeInt32MultiDimVariant(tc.vals, tc.dims)
			dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
			var v ua.Variant
			if err := dec.ReadVariant(&v); err != ua.BadDecodingError && err != ua.BadEncodingLimitsExceeded {
				t.Fatalf("%s: ReadVariant err = %v, want BadDecodingError or BadEncodingLimitsExceeded", tc.name, err)
			}
		})
	}
}

func TestBinaryDecoderReadExtensionObjectLimitReader(t *testing.T) {
	ec := ua.NewEncodingContext()

	t.Run("drains trailing bytes without desyncing outer stream", func(t *testing.T) {
		var body bytes.Buffer
		bodyEnc := ua.NewBinaryEncoder(&body, ec)
		if err := bodyEnc.Encode(ua.Range{Low: 1.5, High: 9.5}); err != nil {
			t.Fatal(err)
		}
		// Append 4 trailing bytes simulating forward-compatible extra fields.
		body.Write([]byte{0xDE, 0xAD, 0xBE, 0xEF})

		var wire bytes.Buffer
		enc := ua.NewBinaryEncoder(&wire, ec)
		_ = enc.WriteNodeID(ua.ObjectIDRangeEncodingDefaultBinary)
		_ = enc.WriteByte(0x01)
		_ = enc.WriteInt32(int32(body.Len()))
		wire.Write(body.Bytes())
		_ = enc.WriteUInt32(0xCAFEBABE)

		dec := ua.NewBinaryDecoder(bytes.NewReader(wire.Bytes()), ec)
		var eo ua.ExtensionObject
		if err := dec.ReadExtensionObject(&eo); err != nil {
			t.Fatalf("ReadExtensionObject with trailing bytes err = %v", err)
		}
		r, ok := eo.(ua.Range)
		if !ok || r.Low != 1.5 || r.High != 9.5 {
			t.Fatalf("decoded ExtensionObject = %#v, want Range{1.5, 9.5}", eo)
		}
		var sentinel uint32
		if err := dec.ReadUInt32(&sentinel); err != nil {
			t.Fatalf("ReadUInt32 sentinel err = %v", err)
		}
		if sentinel != 0xCAFEBABE {
			t.Fatalf("sentinel = 0x%X, want 0xCAFEBABE (stream desynced)", sentinel)
		}
	})

	t.Run("short bodyLen fails without reading past declared boundary", func(t *testing.T) {
		var wire bytes.Buffer
		enc := ua.NewBinaryEncoder(&wire, ec)
		_ = enc.WriteNodeID(ua.ObjectIDRangeEncodingDefaultBinary)
		_ = enc.WriteByte(0x01)
		_ = enc.WriteInt32(4) // Range needs 16 bytes, but bodyLen is 4
		wire.Write([]byte{1, 2, 3, 4})
		wire.Write(bytes.Repeat([]byte{0xAA}, 16))

		r := bytes.NewReader(wire.Bytes())
		dec := ua.NewBinaryDecoder(r, ec)
		var eo ua.ExtensionObject
		if err := dec.ReadExtensionObject(&eo); err != ua.BadDecodingError {
			t.Fatalf("short bodyLen ReadExtensionObject err = %v, want %v", err, ua.BadDecodingError)
		}
		if r.Len() != 16 {
			t.Fatalf("outer reader remaining bytes = %d, want 16 (child read past bodyLen)", r.Len())
		}
	})

	t.Run("truncated trailing bytes on streaming reader rejected", func(t *testing.T) {
		var body bytes.Buffer
		bodyEnc := ua.NewBinaryEncoder(&body, ec)
		if err := bodyEnc.Encode(ua.Range{Low: 2.0, High: 3.0}); err != nil {
			t.Fatal(err)
		}

		var wire bytes.Buffer
		enc := ua.NewBinaryEncoder(&wire, ec)
		_ = enc.WriteNodeID(ua.ObjectIDRangeEncodingDefaultBinary)
		_ = enc.WriteByte(0x01)
		_ = enc.WriteInt32(int32(body.Len() + 8)) // claim 8 trailing bytes, only supply 2
		wire.Write(body.Bytes())
		wire.Write([]byte{0x01, 0x02})

		// Wrap in io.NopCloser so remainingBytes() cannot shortcut via Len().
		dec := ua.NewBinaryDecoder(io.NopCloser(bytes.NewReader(wire.Bytes())), ec)
		var eo ua.ExtensionObject
		if err := dec.ReadExtensionObject(&eo); err != ua.BadDecodingError {
			t.Fatalf("truncated streaming ExtensionObject err = %v, want %v", err, ua.BadDecodingError)
		}
	})

	t.Run("nested ExtensionObject enforces shared maxDepth across child decoders", func(t *testing.T) {
		// Build 40 levels of ExtensionObject(LiteralOperand{Value: Variant(ExtensionObject(...))})
		// Each level adds 2 depth (ReadExtensionObject + ReadVariant) -> 80 > defaultMaxDecodeDepth (64).
		var leaf bytes.Buffer
		enc := ua.NewBinaryEncoder(&leaf, ec)
		_ = enc.WriteNodeID(ua.ObjectIDLiteralOperandEncodingDefaultBinary)
		_ = enc.WriteByte(0x01)
		_ = enc.WriteInt32(1)
		_ = enc.WriteByte(0x00) // Null Variant
		cur := leaf.Bytes()

		for i := 0; i < 40; i++ {
			var body bytes.Buffer
			body.WriteByte(22) // VariantTypeExtensionObject
			body.Write(cur)

			var outer bytes.Buffer
			oenc := ua.NewBinaryEncoder(&outer, ec)
			_ = oenc.WriteNodeID(ua.ObjectIDLiteralOperandEncodingDefaultBinary)
			_ = oenc.WriteByte(0x01)
			_ = oenc.WriteInt32(int32(body.Len()))
			outer.Write(body.Bytes())
			cur = outer.Bytes()
		}

		dec := ua.NewBinaryDecoder(bytes.NewReader(cur), ec)
		var eo ua.ExtensionObject
		if err := dec.ReadExtensionObject(&eo); err != ua.BadEncodingLimitsExceeded {
			t.Fatalf("deeply nested ExtensionObject err = %v, want %v", err, ua.BadEncodingLimitsExceeded)
		}
	})
}

func TestBinaryDecoderSliceDecoderGCSafety(t *testing.T) {
	type innerItem struct {
		Name  string
		Value uint32
	}
	type container struct {
		Items []innerItem
		Empty []string
		Null  []uint32
	}

	ec := ua.NewEncodingContext()
	wantItems := make([]innerItem, 32)
	for i := range wantItems {
		wantItems[i] = innerItem{Name: "item-name-payload", Value: uint32(i + 1)}
	}

	var wire bytes.Buffer
	enc := ua.NewBinaryEncoder(&wire, ec)
	_ = enc.WriteInt32(int32(len(wantItems)))
	for _, it := range wantItems {
		_ = enc.WriteString(it.Name)
		_ = enc.WriteUInt32(it.Value)
	}
	_ = enc.WriteInt32(0)  // empty slice
	_ = enc.WriteInt32(-1) // negative length -> empty slice
	raw := wire.Bytes()

	stopGC := make(chan struct{})
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for {
			select {
			case <-stopGC:
				return
			default:
				runtime.GC()
			}
		}
	}()

	for iter := 0; iter < 200; iter++ {
		var got container
		dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
		if err := dec.Decode(&got); err != nil {
			close(stopGC)
			gcWG.Wait()
			t.Fatalf("iter %d Decode err = %v", iter, err)
		}
		if len(got.Items) != len(wantItems) || len(got.Empty) != 0 || len(got.Null) != 0 {
			close(stopGC)
			gcWG.Wait()
			t.Fatalf("iter %d unexpected lengths: items=%d empty=%d null=%d", iter, len(got.Items), len(got.Empty), len(got.Null))
		}
		for i, it := range got.Items {
			if it != wantItems[i] {
				close(stopGC)
				gcWG.Wait()
				t.Fatalf("iter %d item[%d] = %#v, want %#v", iter, i, it, wantItems[i])
			}
		}
	}
	close(stopGC)
	gcWG.Wait()
}

func TestBinaryDecoderIncrementalSliceAllocationAvoidsOOMAmplification(t *testing.T) {
	ec := ua.NewEncodingContext()

	// Build a 128 KiB payload declaring 100,000 AddNodesItem structs (~180 B each in RAM).
	// Upfront MakeSlice would allocate ~18 MiB; incremental growth stops on first failed element.
	var payload bytes.Buffer
	enc := ua.NewBinaryEncoder(&payload, ec)
	_ = enc.WriteInt32(100_000)
	// Fill remaining bytes with invalid/short data so checkLength passes minWireBytes=1.
	payload.Write(bytes.Repeat([]byte{0xFF}, 130_000))
	raw := payload.Bytes()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	var holder struct {
		Items []ua.AddNodesItem
	}
	dec := ua.NewBinaryDecoder(bytes.NewReader(raw), ec)
	if err := dec.Decode(&holder); err == nil {
		t.Fatal("expected Decode error on malformed AddNodesItem slice")
	}

	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 4<<20 {
		t.Fatalf("Decode allocated %d bytes (> 4 MiB) for malformed large struct slice", allocated)
	}

	// Verify ReadDataValueArray also avoids upfront full allocation on truncated stream.
	var dvBuf bytes.Buffer
	_ = binary.Write(&dvBuf, binary.LittleEndian, int32(100_000))
	dvBuf.Write(bytes.Repeat([]byte{0x01, 0xFF}, 60_000)) // HasValue with invalid variant type 0xFF
	runtime.GC()
	runtime.ReadMemStats(&before)
	var dvs []ua.DataValue
	dec = ua.NewBinaryDecoder(bytes.NewReader(dvBuf.Bytes()), ec)
	if err := dec.ReadDataValueArray(&dvs); err == nil {
		t.Fatal("expected ReadDataValueArray error on invalid variant type")
	}
	runtime.ReadMemStats(&after)
	if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
		t.Fatalf("ReadDataValueArray allocated %d bytes (> 4 MiB)", delta)
	}
}
