package worker

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pdfOf builds a PDF file from its objects. Object 1 is the catalog.
func pdfOf(objs ...string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	var at []int
	for i, o := range objs {
		at = append(at, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range at {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.Bytes()
}

// page builds a PDF with one page, whose content is compressed.
func page(content string) []byte {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write([]byte(content))
	w.Close()
	return pdfOf("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
		fmt.Sprintf("<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream", z.Len(), z.String()))
}

// inItself builds a PDF whose object 1 is in the object stream 1. The library calls itself without end on it.
func inItself() []byte {
	var b, data bytes.Buffer
	b.WriteString("%PDF-1.5\n")
	x := b.Len()
	entry := func(kind byte, f2 uint32) {
		data.WriteByte(kind)
		binary.Write(&data, binary.BigEndian, f2)
		data.WriteByte(0)
	}
	entry(0, 0)
	entry(2, 1)
	entry(1, uint32(x))
	fmt.Fprintf(&b, "2 0 obj\n<< /Type /XRef /Size 3 /W [1 4 1] /Root 1 0 R /Length %d >>\nstream\n%s\nendstream\nendobj\nstartxref\n%d\n%%%%EOF\n", data.Len(), data.String(), x)
	return b.Bytes()
}

// FR-049.1: a PDF that would run without end, use all memory, or crash the reader ends only its own job.
func TestFR049_1_HostilePDF(t *testing.T) {
	ctx := context.Background()
	if s, err := PDFText(ctx, page("BT /F1 12 Tf (PELICAN) Tj ET")); err != nil || !strings.Contains(s, "PELICAN") {
		t.Fatalf("%q %v", s, err)
	}
	old := pdfTime
	t.Cleanup(func() { pdfTime = old }) // after the parallel parts
	pdfTime = 2 * time.Second
	for name, b := range map[string][]byte{
		"huge page count": pdfOf("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 9000000000000000000 /Kids [] >>"),
		"page tree loop":  pdfOf("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 1 /Kids [3 0 R] >>", "<< /Type /Page /Parent 3 0 R >>"),
		"endless calls":   inItself(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			if _, err := PDFText(ctx, b); !errors.Is(err, ErrLimit) {
				t.Fatal(err)
			}
			if d := time.Since(start); d > 15*time.Second {
				t.Fatalf("took %s", d)
			}
		})
	}
	t.Run("too much text", func(t *testing.T) {
		b := page("BT /F1 12 Tf " + strings.Repeat("("+strings.Repeat("A", 1024)+") Tj ", 40000) + "ET")
		if s, err := PDFText(ctx, b); err == nil {
			t.Fatalf("%d bytes of text from a file of %d bytes", len(s), len(b))
		}
	})
}

func check(t *testing.T, schema, value string) (*Problem, error) {
	t.Helper()
	return CheckSchemas(context.Background(), []json.RawMessage{json.RawMessage(schema)}, []Value{{JSON: json.RawMessage(value)}})
}

// FR-049.1: a small schema whose check doubles its work at each level, and a number that is too large for the library.
func TestFR049_1_HostileSchema(t *testing.T) {
	defer func(d time.Duration) { schemaTime = d }(schemaTime)
	schemaTime = 2 * time.Second
	var defs []string
	for i := range 40 {
		defs = append(defs, fmt.Sprintf(`"a%d":{"allOf":[{"$ref":"#/$defs/a%d"},{"$ref":"#/$defs/a%d"}]}`, i, i+1, i+1))
	}
	bomb := `{"$ref":"#/$defs/a0","$defs":{` + strings.Join(append(defs, `"a40":{"type":"object"}`), ",") + `}}`
	start := time.Now()
	if _, err := check(t, bomb, `{}`); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("took %s", d)
	}
	if p, err := check(t, `{"minimum":1}`, `1e99999999`); err == nil && p == nil {
		t.Fatal("a number that the library cannot hold was accepted")
	}
}

// FR-049.2: a schema reads no file and no URL, and its errors do not tell whether a file exists.
func TestFR049_2_SchemaReadsNoFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(f, []byte(`{"const":"topsecret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, ref := range []string{"file://" + f, "file://" + f + "x", f, "https://example.invalid/s.json", "auth.json"} {
		p, err := check(t, fmt.Sprintf(`{"$ref":%q}`, ref), `{}`)
		if err != nil || p == nil || p.InValue || strings.Contains(p.Msg, "topsecret") {
			t.Fatalf("%s: %+v %v", ref, p, err)
		}
		msgs = append(msgs, strings.ReplaceAll(p.Msg, ref, ""))
	}
	if msgs[0] != msgs[1] {
		t.Fatalf("the messages tell whether the file exists:\n%s\n%s", msgs[0], msgs[1])
	}
	for _, s := range []string{`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`,
		`{"$schema":"https://json-schema.org/draft/2020-12/schema","$ref":"#/$defs/a","$defs":{"a":{"type":"object"}}}`} {
		if p, err := check(t, s, `{}`); p != nil || err != nil {
			t.Fatalf("%s: %+v %v", s, p, err)
		}
		if p, err := check(t, s, `1`); p == nil || !p.InValue || err != nil {
			t.Fatalf("%s: %+v %v", s, p, err)
		}
	}
}

func TestCancelEndsTheJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	PDFText(ctx, pdfOf("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Count 9000000000000000000 /Kids [] >>"))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %s", d)
	}
}

// FR-049.2: references inside the schema work, and so does a property with the name $ref.
func TestFR049_2_LocalRefs(t *testing.T) {
	for _, s := range []string{
		`{"$schema":"https://json-schema.org/draft/2020-12/schema","$id":"https://example.com/a.json","type":"object","properties":{"a":{"$ref":"#/$defs/a"},"b":{"$ref":"#"}},"$defs":{"a":{"type":"string"}}}`,
		`{"type":"object","properties":{"$ref":{"type":"string"}},"required":["$ref"]}`,
	} {
		if p, err := CheckSchemas(context.Background(), []json.RawMessage{json.RawMessage(s)}, nil); p != nil || err != nil {
			t.Errorf("%s: %+v %v", s, p, err)
		}
	}
	for _, s := range []string{`{"$defs":{"a":{"$ref":"other.json"}}}`, `{"$defs":{"a":{"$dynamicRef":"http://127.0.0.1/"}}}`} {
		if p, err := CheckSchemas(context.Background(), []json.RawMessage{json.RawMessage(s)}, nil); p == nil || err != nil {
			t.Errorf("%s: %+v %v", s, p, err)
		}
	}
}
