// Package mimesnifftest builds minimal files of every type mimesniff.Detect
// names, for the tests of Detect and of the sites that label attachments
// with it.
package mimesnifftest

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"hash/crc32"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/mimesniff"
)

// Fixture is one minimal file and what Detect must read from it.
type Fixture struct {
	// Filename carries the extension Detect reads for an OLE2 file.
	Filename string
	Data     []byte
	// Want is the MIME Detect names.
	Want string
	// Sniffed is the label DetectContentType gives the same bytes.
	Sniffed string
}

// Entry is one member of a ZIP built by Zip.
type Entry struct {
	Name string
	Body string
	// Stored writes the member uncompressed, with its sizes in the local
	// header (no data descriptor), the way OpenDocument writes `mimetype`.
	Stored bool
}

// Zip builds an archive of entries, in order.
func Zip(t testing.TB, entries ...Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		if e.Stored {
			body := []byte(e.Body)
			hdr := &zip.FileHeader{
				Name:               e.Name,
				Method:             zip.Store,
				CRC32:              crc32.ChecksumIEEE(body),
				CompressedSize64:   uint64(len(body)),
				UncompressedSize64: uint64(len(body)),
			}
			part, err := w.CreateRaw(hdr)
			if err != nil {
				t.Fatalf("zip fixture: create %s: %v", e.Name, err)
			}
			if _, err := part.Write(body); err != nil {
				t.Fatalf("zip fixture: write %s: %v", e.Name, err)
			}
			continue
		}
		part, err := w.Create(e.Name)
		if err != nil {
			t.Fatalf("zip fixture: create %s: %v", e.Name, err)
		}
		if _, err := part.Write([]byte(e.Body)); err != nil {
			t.Fatalf("zip fixture: write %s: %v", e.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip fixture: close: %v", err)
	}
	return buf.Bytes()
}

// OOXML builds an Office Open XML package whose main part is main, with
// a VBA project beside it when macros is set.
func OOXML(t testing.TB, main string, macros bool) []byte {
	t.Helper()
	var extra []Entry
	if macros {
		dir, _, _ := strings.Cut(main, "/")
		extra = append(extra, Entry{Name: dir + "/vbaProject.bin", Body: "\xD0\xCF\x11\xE0"})
	}
	return Package(t, `<?xml version="1.0"?><Types/>`, main, extra...)
}

// Package builds an Office Open XML package declaring contentTypes, whose
// main part is main, followed by extra.
func Package(t testing.TB, contentTypes, main string, extra ...Entry) []byte {
	t.Helper()
	entries := []Entry{
		{Name: "[Content_Types].xml", Body: contentTypes},
		{Name: "_rels/.rels", Body: `<?xml version="1.0"?><Relationships/>`},
		{Name: main, Body: `<?xml version="1.0"?><root/>`},
	}
	return Zip(t, append(entries, extra...)...)
}

// OggPage is the first page of an Ogg stream whose first packet is packet.
func OggPage(packet string) []byte {
	page := []byte("OggS\x00\x02")
	page = append(page, make([]byte, 20)...)  // granule, serial, sequence, checksum
	page = append(page, 1, byte(len(packet))) // one segment
	return append(append(page, packet...), make([]byte, 32)...)
}

// OpenDocument builds a package whose first entry is a stored `mimetype`
// naming kind, the layout OpenDocument and EPUB share.
func OpenDocument(t testing.TB, kind string) []byte {
	t.Helper()
	return Zip(t,
		Entry{Name: "mimetype", Body: kind, Stored: true},
		Entry{Name: "META-INF/manifest.xml", Body: `<?xml version="1.0"?><manifest/>`},
		Entry{Name: "content.xml", Body: `<?xml version="1.0"?><content/>`},
	)
}

// OLE2 is a compound-file header: the magic, then padding.
func OLE2() []byte {
	return append([]byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}, make([]byte, 504)...)
}

// Gzip compresses a short text.
func Gzip(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write([]byte("hello\n")); err != nil {
		t.Fatalf("gzip fixture: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip fixture: %v", err)
	}
	return buf.Bytes()
}

// Tar archives one short file.
func Tar(t testing.TB) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	body := []byte("hello\n")
	if err := w.WriteHeader(&tar.Header{Name: "notes.txt", Mode: 0o644, Size: int64(len(body))}); err != nil {
		t.Fatalf("tar fixture: %v", err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("tar fixture: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("tar fixture: %v", err)
	}
	return buf.Bytes()
}

// padded is magic followed by zeros, long enough for any signature.
func padded(magic string) []byte {
	return append([]byte(magic), make([]byte, 64)...)
}

// All returns one fixture per type Detect names, office documents and the
// base types an upload allowlist carries alike.
func All(t testing.TB) []Fixture {
	t.Helper()
	const text = "text/plain; charset=utf-8"
	same := func(filename string, data []byte, kind string) Fixture {
		return Fixture{Filename: filename, Data: data, Want: kind, Sniffed: kind}
	}
	return []Fixture{
		same("logo.png", padded("\x89PNG\x0D\x0A\x1A\x0A"), "image/png"),
		same("photo.jpg", padded("\xFF\xD8\xFF\xE0"), "image/jpeg"),
		same("anim.gif", padded("GIF89a"), "image/gif"),
		same("pic.webp", padded("RIFF\x00\x00\x00\x00WEBPVP"), "image/webp"),
		same("spec.pdf", padded("%PDF-1.7\n"), "application/pdf"),
		same("notes.txt", []byte("hello, world\n"), text),
		{Filename: "notes.md", Data: []byte("# Notes\n\n- one\n"), Want: "text/markdown; charset=utf-8", Sniffed: text},
		{Filename: "table.csv", Data: []byte("a,b\n1,2\n"), Want: "text/csv; charset=utf-8", Sniffed: text},
		{Filename: "data.json", Data: []byte(`{"a": 1}`), Want: "application/json", Sniffed: text},
		{Filename: "config.yaml", Data: []byte("a: 1\n"), Want: "application/yaml", Sniffed: text},
		same("track.mp3", padded("ID3\x04"), "audio/mpeg"),
		same("clip.webm", padded("\x1A\x45\xDF\xA3"), "video/webm"),
		same("tool.bin", padded("\x7FELF\x02\x01\x01"), mimesniff.OctetStream),
		same("bundle.zip", Zip(t, Entry{Name: "a.txt", Body: "a"}), mimesniff.Zip),
		same("stream.ogg", padded("OggS\x00\x02"), mimesniff.Ogg),
		{Filename: "voice.opus", Data: OggPage("OpusHead\x01\x02"), Want: mimesniff.AudioOgg, Sniffed: mimesniff.Ogg},
		{Filename: "song.ogg", Data: OggPage("\x01vorbis\x00\x00"), Want: mimesniff.AudioOgg, Sniffed: mimesniff.Ogg},
		{Filename: "film.ogv", Data: OggPage("\x80theora\x03\x02"), Want: mimesniff.VideoOgg, Sniffed: mimesniff.Ogg},
		{Filename: "logs.gz", Data: Gzip(t), Want: mimesniff.Gzip, Sniffed: "application/x-gzip"},
		{Filename: "src.tar", Data: Tar(t), Want: mimesniff.Tar, Sniffed: mimesniff.OctetStream},
		{Filename: "letter.rtf", Data: []byte(`{\rtf1\ansi Hello}`), Want: mimesniff.RTF, Sniffed: text},
		{Filename: "spec.docx", Data: OOXML(t, "word/document.xml", false), Want: mimesniff.DOCX, Sniffed: mimesniff.Zip},
		{Filename: "budget.xlsx", Data: OOXML(t, "xl/workbook.xml", false), Want: mimesniff.XLSX, Sniffed: mimesniff.Zip},
		{Filename: "deck.pptx", Data: OOXML(t, "ppt/presentation.xml", false), Want: mimesniff.PPTX, Sniffed: mimesniff.Zip},
		{Filename: "spec.docm", Data: OOXML(t, "word/document.xml", true), Want: mimesniff.DOCM, Sniffed: mimesniff.Zip},
		{Filename: "budget.xlsm", Data: OOXML(t, "xl/workbook.xml", true), Want: mimesniff.XLSM, Sniffed: mimesniff.Zip},
		{Filename: "deck.pptm", Data: OOXML(t, "ppt/presentation.xml", true), Want: mimesniff.PPTM, Sniffed: mimesniff.Zip},
		{Filename: "spec.doc", Data: OLE2(), Want: mimesniff.DOC, Sniffed: mimesniff.OctetStream},
		{Filename: "budget.xls", Data: OLE2(), Want: mimesniff.XLS, Sniffed: mimesniff.OctetStream},
		{Filename: "deck.ppt", Data: OLE2(), Want: mimesniff.PPT, Sniffed: mimesniff.OctetStream},
		{Filename: "spec.odt", Data: OpenDocument(t, mimesniff.ODT), Want: mimesniff.ODT, Sniffed: mimesniff.Zip},
		{Filename: "budget.ods", Data: OpenDocument(t, mimesniff.ODS), Want: mimesniff.ODS, Sniffed: mimesniff.Zip},
		{Filename: "deck.odp", Data: OpenDocument(t, mimesniff.ODP), Want: mimesniff.ODP, Sniffed: mimesniff.Zip},
		{Filename: "book.epub", Data: OpenDocument(t, mimesniff.EPUB), Want: mimesniff.EPUB, Sniffed: mimesniff.Zip},
	}
}
