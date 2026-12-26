package mimesniff_test

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/mimesniff"
	"github.com/iterion-cloud/iterion/pkg/mimesniff/mimesnifftest"
)

func detectResult(t *testing.T, data []byte, filename string) mimesniff.Result {
	t.Helper()
	got, err := mimesniff.Detect(bytes.NewReader(data), int64(len(data)), filename)
	if err != nil {
		t.Fatalf("Detect(%s): %v", filename, err)
	}
	return got
}

func detect(t *testing.T, data []byte, filename string) string {
	t.Helper()
	return detectResult(t, data, filename).MIME
}

func TestDetectNamesEveryFixture(t *testing.T) {
	for _, f := range mimesnifftest.All(t) {
		t.Run(f.Filename, func(t *testing.T) {
			got := detectResult(t, f.Data, f.Filename)
			if got.MIME != f.Want {
				t.Fatalf("Detect(%s).MIME = %q, want %q", f.Filename, got.MIME, f.Want)
			}
			// The unrefined label travels beside it, so an allowlist
			// written for it matches.
			if got.Sniffed != f.Sniffed {
				t.Fatalf("Detect(%s).Sniffed = %q, want %q", f.Filename, got.Sniffed, f.Sniffed)
			}
		})
	}
}

// TestDetectOfficeTypesAreFixtures keeps OfficeTypes and the fixtures in
// step: an allowlist built from OfficeTypes accepts nothing Detect cannot
// produce.
func TestDetectOfficeTypesAreFixtures(t *testing.T) {
	produced := map[string]bool{}
	for _, f := range mimesnifftest.All(t) {
		produced[f.Want] = true
	}
	for _, kind := range mimesniff.OfficeTypes {
		if !produced[kind] {
			t.Errorf("OfficeTypes lists %q, which no fixture produces", kind)
		}
	}
}

func TestDetectReadsTheDirectoryCaseInsensitively(t *testing.T) {
	data := mimesnifftest.Zip(t,
		mimesnifftest.Entry{Name: "[CONTENT_TYPES].XML", Body: "<Types/>"},
		mimesnifftest.Entry{Name: "Word/Document.xml", Body: "<root/>"},
	)
	if got := detect(t, data, "upper.docx"); got != mimesniff.DOCX {
		t.Fatalf("Detect = %q, want %q", got, mimesniff.DOCX)
	}
}

// A writer that streams the `mimetype` entry leaves zero sizes in its
// local header and the real ones in the central directory: Detect reads
// the latter.
func TestDetectReadsAStreamedMimetype(t *testing.T) {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	part, err := w.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(mimesniff.ODT)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := detect(t, buf.Bytes(), "streamed.odt"); got != mimesniff.ODT {
		t.Fatalf("Detect = %q, want %q", got, mimesniff.ODT)
	}
}

func TestDetectLeavesOtherArchivesZip(t *testing.T) {
	docx := mimesnifftest.OOXML(t, "word/document.xml", false)
	cases := map[string][]byte{
		"mimetype compressed": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "mimetype", Body: mimesniff.ODT},
		),
		"mimetype outside the closed set": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "mimetype", Body: "text/html", Stored: true},
		),
		"mimetype not first": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "content.xml", Body: "<content/>"},
			mimesnifftest.Entry{Name: "mimetype", Body: mimesniff.ODT, Stored: true},
		),
		"mimetype spelled in capitals": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "MIMETYPE", Body: mimesniff.ODT, Stored: true},
		),
		"main part without content types": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "word/document.xml", Body: "<root/>"},
		),
		"content types without a main part": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "[Content_Types].xml", Body: "<Types/>"},
		),
		"end record cut off": docx[:len(docx)-10],
		"zip64 entry count":  patchEnd(t, docx, 10, 0xFF, 0xFF),
		"directory past its end record": patchEnd(t, docx, 12,
			byte(len(docx)), byte(len(docx)>>8), byte(len(docx)>>16), 0),
		"corrupt directory record": corruptDirectory(t, docx),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if got := detect(t, data, "archive.docx"); got != mimesniff.Zip {
				t.Fatalf("Detect = %q, want %q", got, mimesniff.Zip)
			}
		})
	}
}

// The bounds are what keep a crafted archive from costing the server its
// memory: past either one the directory is not read, and a document
// hidden behind it stays an archive.
func TestDetectBoundsTheDirectory(t *testing.T) {
	base := []mimesnifftest.Entry{
		{Name: "[Content_Types].xml", Body: "<Types/>"},
		{Name: "word/document.xml", Body: "<root/>"},
	}
	t.Run("entries", func(t *testing.T) {
		entries := append([]mimesnifftest.Entry{}, base...)
		for i := len(entries); i <= 4096; i++ {
			entries = append(entries, mimesnifftest.Entry{Name: fmt.Sprintf("word/media/%d.bin", i)})
		}
		if got := detect(t, mimesnifftest.Zip(t, entries...), "many.docx"); got != mimesniff.Zip {
			t.Fatalf("Detect over 4096 entries = %q, want %q", got, mimesniff.Zip)
		}
		within := mimesnifftest.Zip(t, entries[:4096]...)
		if got := detect(t, within, "many.docx"); got != mimesniff.DOCX {
			t.Fatalf("Detect at 4096 entries = %q, want %q", got, mimesniff.DOCX)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		for _, e := range base {
			part, err := w.Create(e.Name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
		// 17 records carrying a 64 KiB comment each: a directory past 1 MiB.
		comment := strings.Repeat("c", 0xFFFF)
		for i := range 17 {
			if _, err := w.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("pad%d", i), Comment: comment}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if got := detect(t, buf.Bytes(), "wide.docx"); got != mimesniff.Zip {
			t.Fatalf("Detect over 1 MiB of directory = %q, want %q", got, mimesniff.Zip)
		}
	})
}

func TestDetectOLE2NeedsAKnownExtension(t *testing.T) {
	if got := detect(t, mimesnifftest.OLE2(), "MEMO.DOC"); got != mimesniff.DOC {
		t.Fatalf("Detect(MEMO.DOC) = %q, want %q", got, mimesniff.DOC)
	}
	if got := detect(t, mimesnifftest.OLE2(), "mail.msg"); got != mimesniff.OctetStream {
		t.Fatalf("Detect(mail.msg) = %q, want %q", got, mimesniff.OctetStream)
	}
	// The extension never names a type the bytes do not prove.
	if got := detect(t, []byte("plain text"), "spec.doc"); got != "text/plain; charset=utf-8" {
		t.Fatalf("Detect(text named .doc) = %q", got)
	}
}

// failingReader serves data for its first okCalls reads, then fails.
type failingReader struct {
	data    []byte
	okCalls int
	calls   *int
}

var errDisk = errors.New("disk read failed")

func (r failingReader) ReadAt(p []byte, off int64) (int, error) {
	*r.calls++
	if *r.calls > r.okCalls {
		return 0, errDisk
	}
	return bytes.NewReader(r.data).ReadAt(p, off)
}

func TestDetectReportsReadFailures(t *testing.T) {
	docx := mimesnifftest.OOXML(t, "word/document.xml", false)
	for name, okCalls := range map[string]int{
		"head": 0, "end record": 1, "directory": 2,
		"content types header": 3, "content types data": 4,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			_, err := mimesniff.Detect(failingReader{data: docx, okCalls: okCalls, calls: &calls}, int64(len(docx)), "spec.docx")
			if !errors.Is(err, errDisk) {
				t.Fatalf("err = %v, want %v", err, errDisk)
			}
		})
	}
	t.Run("mimetype entry", func(t *testing.T) {
		odt := mimesnifftest.OpenDocument(t, mimesniff.ODT)
		for okCalls := 3; okCalls <= 4; okCalls++ {
			calls := 0
			_, err := mimesniff.Detect(failingReader{data: odt, okCalls: okCalls, calls: &calls}, int64(len(odt)), "spec.odt")
			if !errors.Is(err, errDisk) {
				t.Fatalf("okCalls=%d: err = %v, want %v", okCalls, err, errDisk)
			}
		}
	})
	t.Run("size larger than the data", func(t *testing.T) {
		_, err := mimesniff.Detect(bytes.NewReader([]byte("short")), 100, "notes.txt")
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want %v", err, io.ErrUnexpectedEOF)
		}
	})
}

// patchEnd overwrites bytes of the end-of-central-directory record, which
// these fixtures end with (they carry no archive comment).
func patchEnd(t *testing.T, data []byte, at int, values ...byte) []byte {
	t.Helper()
	out := append([]byte{}, data...)
	end := len(out) - 22
	if string(out[end:end+4]) != "PK\x05\x06" {
		t.Fatal("fixture does not end with its end record")
	}
	copy(out[end+at:], values)
	return out
}

// corruptDirectory breaks the signature of the first central-directory
// record.
func corruptDirectory(t *testing.T, data []byte) []byte {
	t.Helper()
	out := append([]byte{}, data...)
	i := bytes.Index(out, []byte("PK\x01\x02"))
	if i < 0 {
		t.Fatal("fixture has no central directory record")
	}
	out[i+3] = 0xFF
	return out
}

// A package says it carries macros in its [Content_Types].xml: a VBA
// project need not sit under its usual name, an Excel 4.0 macro sheet has
// none, and LibreOffice's VBA filters declare the macro-enabled main part.
func TestDetectReadsTheDeclaredMacros(t *testing.T) {
	const (
		macroMain = `<Types><Override PartName="/word/document.xml" ContentType="application/vnd.ms-word.document.macroEnabled.main+xml"/></Types>`
		vbaByExt  = `<Types><Default Extension="bin" ContentType="application/vnd.ms-office.vbaProject"/></Types>`
		macroXLM  = `<Types><Override PartName="/xl/macrosheets/sheet1.xml" ContentType="application/vnd.ms-excel.macrosheet+xml"/></Types>`
		oleObject = `<Types><Default Extension="bin" ContentType="application/vnd.openxmlformats-officedocument.oleObject"/></Types>`
	)
	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"macro-enabled main part", mimesnifftest.Package(t, macroMain, "word/document.xml"), mimesniff.DOCM},
		{"vba project renamed", mimesnifftest.Package(t, vbaByExt, "word/document.xml",
			mimesnifftest.Entry{Name: "word/macros.bin", Body: "vba"}), mimesniff.DOCM},
		{"excel 4.0 macro sheet", mimesnifftest.Package(t, macroXLM, "xl/workbook.xml",
			mimesnifftest.Entry{Name: "xl/macrosheets/sheet1.xml", Body: "<xm/>"}), mimesniff.XLSM},
		{"declaration in upper case", mimesnifftest.Package(t, strings.ToUpper(macroMain), "word/document.xml"), mimesniff.DOCM},
		{"embedded ole object", mimesnifftest.Package(t, oleObject, "word/document.xml",
			mimesnifftest.Entry{Name: "word/embeddings/oleObject1.bin", Body: "ole"}), mimesniff.DOCX},
		{"stored declaration", mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "[Content_Types].xml", Body: macroMain, Stored: true},
			mimesnifftest.Entry{Name: "word/document.xml", Body: "<root/>"},
		), mimesniff.DOCM},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := detect(t, c.data, "file.docx"); got != c.want {
				t.Fatalf("Detect = %q, want %q", got, c.want)
			}
		})
	}
}

// A declaration Detect cannot read within its bounds leaves no package it
// can vouch for: the file stays an archive, never a macro-free document.
func TestDetectRefusesAnUnreadableDeclaration(t *testing.T) {
	random := make([]byte, 70<<10)
	if _, err := rand.NewChaCha8([32]byte{1}).Read(random); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"stored past the bound": mimesnifftest.Zip(t,
			mimesnifftest.Entry{Name: "[Content_Types].xml", Body: string(random), Stored: true},
			mimesnifftest.Entry{Name: "word/document.xml", Body: "<root/>"},
		),
		"inflates past the bound": mimesnifftest.Package(t, "<Types>"+strings.Repeat(" ", 1<<20)+"</Types>", "word/document.xml"),
		"not deflate":             corruptContentTypes(t),
		"corrupt deflate stream":  corruptDeflate(t),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			if got := detect(t, data, "file.docx"); got != mimesniff.Zip {
				t.Fatalf("Detect = %q, want %q", got, mimesniff.Zip)
			}
		})
	}
}

// corruptContentTypes is a docx whose [Content_Types].xml claims an
// unknown compression method.
func corruptContentTypes(t *testing.T) []byte {
	t.Helper()
	data := mimesnifftest.OOXML(t, "word/document.xml", false)
	name := []byte("[Content_Types].xml")
	i := bytes.Index(data, []byte("PK\x01\x02"))
	if i < 0 || !bytes.Equal(data[i+46:i+46+len(name)], name) {
		t.Fatal("first directory record is not the content types part")
	}
	out := append([]byte{}, data...)
	binary.LittleEndian.PutUint16(out[i+10:], 12) // bzip2: neither stored nor deflate
	return out
}

// corruptDeflate is a docx whose [Content_Types].xml, written first,
// opens with a deflate block of the reserved type.
func corruptDeflate(t *testing.T) []byte {
	t.Helper()
	data := mimesnifftest.OOXML(t, "word/document.xml", false)
	if string(data[:4]) != "PK\x03\x04" {
		t.Fatal("fixture does not open with a local header")
	}
	nameLen := int(binary.LittleEndian.Uint16(data[26:]))
	extraLen := int(binary.LittleEndian.Uint16(data[28:]))
	if string(data[30:30+nameLen]) != "[Content_Types].xml" {
		t.Fatal("first entry is not the content types part")
	}
	out := append([]byte{}, data...)
	out[30+nameLen+extraLen] = 0xFF // BFINAL=1, BTYPE=11: reserved
	return out
}

// The bound on memory holds for names Detect never looks up: a directory
// of long names, invalid UTF-8 included, costs about its own size.
func TestDetectKeepsOnlyTheNamesItLooksUp(t *testing.T) {
	entries := []mimesnifftest.Entry{
		{Name: "[Content_Types].xml", Body: "<Types/>"},
		{Name: "word/document.xml", Body: "<root/>"},
	}
	for i := range 15 {
		entries = append(entries, mimesnifftest.Entry{Name: fmt.Sprintf("%02d", i) + strings.Repeat("\xFF", 65000)})
	}
	data := mimesnifftest.Zip(t, entries...)
	if got := detect(t, data, "long.docx"); got != mimesniff.DOCX {
		t.Fatalf("Detect = %q, want %q", got, mimesniff.DOCX)
	}
	const calls = 5
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range calls {
		if _, err := mimesniff.Detect(bytes.NewReader(data), int64(len(data)), "long.docx"); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	perCall := (after.TotalAlloc - before.TotalAlloc) / calls
	if limit := uint64(len(data)) + 512<<10; perCall > limit {
		t.Fatalf("Detect allocates %d bytes per call on a %d-byte file, want at most %d", perCall, len(data), limit)
	}
}

// The first packet starts after the page's segment table, however many
// lacing values it holds.
func TestDetectFindsTheOggPacketAfterTheSegmentTable(t *testing.T) {
	page := []byte("OggS\x00\x02")
	page = append(page, make([]byte, 20)...)
	page = append(page, 2, 255, 10) // two segments: one 265-byte packet
	page = append(page, "OpusHead"...)
	page = append(page, make([]byte, 300)...)
	if got := detect(t, page, "voice.opus"); got != mimesniff.AudioOgg {
		t.Fatalf("Detect = %q, want %q", got, mimesniff.AudioOgg)
	}
}

func TestIsActiveNamesWhatABrowserExecutes(t *testing.T) {
	for _, m := range []string{
		"text/html", "TEXT/HTML; charset=utf-8", "application/xhtml+xml",
		"image/svg+xml", "text/xml", "application/xml",
		"text/javascript", "application/javascript", "application/x-javascript",
		"application/rss+xml", "application/atom+xml; charset=utf-8",
		"text/html;;garbage", // unparsable parameters keep their base
	} {
		if !mimesniff.IsActive(m) {
			t.Errorf("IsActive(%q) = false, want true", m)
		}
	}
	for _, m := range []string{
		"text/plain; charset=utf-8", "application/json", "application/pdf",
		mimesniff.DOCX, mimesniff.EPUB, "image/png", "application/octet-stream", "",
	} {
		if mimesniff.IsActive(m) {
			t.Errorf("IsActive(%q) = true, want false", m)
		}
	}
}

// Plain text takes the format its extension names from a closed set; an
// extension outside it, an executable one included, leaves it plain.
func TestDetectNamesTextByItsExtension(t *testing.T) {
	text := []byte("plain words\n")
	for name, want := range map[string]string{
		"README.MD":  "text/markdown; charset=utf-8",
		"feed.xml":   "text/plain; charset=utf-8",
		"page.html":  "text/plain; charset=utf-8",
		"notes":      "text/plain; charset=utf-8",
		"build.toml": "application/toml",
		"rows.tsv":   "text/tab-separated-values; charset=utf-8",
	} {
		got := detectResult(t, text, name)
		if got.MIME != want {
			t.Errorf("Detect(%s).MIME = %q, want %q", name, got.MIME, want)
		}
		if got.Sniffed != "text/plain; charset=utf-8" {
			t.Errorf("Detect(%s).Sniffed = %q, want text/plain", name, got.Sniffed)
		}
	}
}

func TestMatchReadsTypeAndSubtype(t *testing.T) {
	cases := []struct {
		m        string
		patterns []string
		want     bool
	}{
		{"image/png", []string{"image/*"}, true},
		{"IMAGE/PNG; q=1", []string{"image/png"}, true},
		{"text/plain; charset=utf-8", []string{"text/plain; charset=latin1"}, true},
		{"application/json", []string{"*/*"}, true},
		{"application/json", []string{"*"}, false},
		{"application/json", []string{"application/yaml", "text/*"}, false},
		{"text/csv", []string{"text/*"}, true},
		{"", []string{"*/*"}, false},
		{"garbage", []string{"*/*"}, false},
	}
	for _, c := range cases {
		if got := mimesniff.Match(c.m, c.patterns); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.m, c.patterns, got, c.want)
		}
	}
}
