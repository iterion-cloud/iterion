// Package mimesniff names the content type of an attachment from its bytes.
//
// It is how the attachments an operator or an author hands a run get their
// MIME: an upload, a gate answer given from the CLI, a bundle's default
// attachment and a `context` binding's document all come through Detect,
// so the label `{{attachments.<name>.mime}}` reports and the type an upload
// allowlist judges are one vocabulary. A CLI answer that is not a regular
// file is the exception: never read ahead, it takes its extension's type.
// A file a tool declares falls back on Detect when neither its declaration
// nor its extension names it.
//
// The base is net/http's DetectContentType over the first 512 bytes. A few
// formats it stops short of are named further, because what they hold is
// what the operator means: a ZIP may be a Word, Excel, PowerPoint,
// OpenDocument or EPUB document, an OLE2 compound file is a legacy Office
// document, an Ogg stream is audio or video, plain text is markdown, CSV,
// JSON, YAML or TOML by its extension. Result.Sniffed keeps the base name,
// so an accept_mime or an allowlist written for either name matches. Every
// read is bounded: a
// crafted file costs about twice maxDirectoryBytes of memory, and the one
// entry ever decompressed, an Office package's `[Content_Types].xml`, is
// capped at maxContentTypesBytes.
//
// A name says what a file's structure shows; Detect does not validate the
// document. A crafted file can carry two structures and take either name,
// and the macro-enabled names are a hint, not a control: a package can
// hide its macros from them, and legacy Office and OpenDocument files
// carry macros under their plain types.
package mimesniff

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
)

// Content types Detect produces beyond DetectContentType's own table.
const (
	OctetStream = "application/octet-stream"
	Zip         = "application/zip"
	Gzip        = "application/gzip"
	Tar         = "application/x-tar"
	RTF         = "application/rtf"
	EPUB        = "application/epub+zip"
	Ogg         = "application/ogg"
	AudioOgg    = "audio/ogg"
	VideoOgg    = "video/ogg"

	DOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	XLSX = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	PPTX = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	DOCM = "application/vnd.ms-word.document.macroEnabled.12"
	XLSM = "application/vnd.ms-excel.sheet.macroEnabled.12"
	PPTM = "application/vnd.ms-powerpoint.presentation.macroEnabled.12"

	DOC = "application/msword"
	XLS = "application/vnd.ms-excel"
	PPT = "application/vnd.ms-powerpoint"

	ODT = "application/vnd.oasis.opendocument.text"
	ODS = "application/vnd.oasis.opendocument.spreadsheet"
	ODP = "application/vnd.oasis.opendocument.presentation"
)

// OfficeTypes lists every document type Detect can name inside a ZIP or
// OLE2 container, plus RTF: the set an upload allowlist adds to accept
// office documents.
var OfficeTypes = []string{
	DOCX, XLSX, PPTX, DOCM, XLSM, PPTM,
	DOC, XLS, PPT,
	ODT, ODS, ODP,
	RTF, EPUB,
}

// Result is what Detect reads from a file.
type Result struct {
	// MIME is the content type Detect names.
	MIME string
	// Sniffed is DetectContentType's answer for the same bytes, the label
	// without Detect's refinement (application/zip for a .docx,
	// application/x-gzip for a .gz). An allowlist written for those labels
	// matches it, so naming a format more precisely never takes away what
	// such a list accepts.
	Sniffed string
}

const (
	// headLen is how much DetectContentType reads.
	headLen = 512
	// maxDirectoryBytes bounds the ZIP central directory Detect reads. An
	// office document lists tens to a few hundred parts, a few KiB; a
	// bigger directory is left an archive rather than read.
	maxDirectoryBytes = 1 << 20
	// maxDirectoryEntries bounds the entries walked in that directory.
	maxDirectoryEntries = 4096
	// maxNameBytes is the longest entry name Detect keeps: every name it
	// looks up is shorter, so a longer one is never copied.
	maxNameBytes = 32
	// maxMimetypeBytes bounds the ODF/EPUB `mimetype` entry: its value is
	// one short media type.
	maxMimetypeBytes = 256
	// maxContentTypesBytes bounds an Office package's `[Content_Types].xml`,
	// compressed and inflated alike. Office writes a few KiB.
	maxContentTypesBytes = 64 << 10
)

var (
	ole2Magic = []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	rtfMagic  = []byte(`{\rtf`)
	tarMagic  = []byte("ustar")
)

// oleByExtension names a legacy Office document by its extension. The
// bytes prove the OLE2 container; telling a Word file from an Excel one
// would mean walking the compound file's own directory, so the extension
// chooses only among the types that container holds. A misnamed file is
// still an OLE2 document, never an active type.
var oleByExtension = map[string]string{
	".doc": DOC,
	".xls": XLS,
	".ppt": PPT,
}

// textByExtension names plain text by its extension: the bytes prove it
// text, the extension chooses among the text formats an author names in an
// accept_mime. A closed set, none of them a type a browser executes; any
// other extension (.xml, .html, .svg among them) leaves it text/plain.
var textByExtension = map[string]string{
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".csv":      "text/csv",
	".tsv":      "text/tab-separated-values",
	".json":     "application/json",
	".yaml":     "application/yaml",
	".yml":      "application/yaml",
	".toml":     "application/toml",
}

// opendocumentTypes is the closed set a ZIP's `mimetype` entry may name.
// Any other value leaves the file a plain archive: the entry is the
// uploader's text, not a type Detect would otherwise produce.
var opendocumentTypes = map[string]bool{
	ODT:  true,
	ODS:  true,
	ODP:  true,
	EPUB: true,
}

// oggCodecs names an Ogg stream by the identification header its first
// packet opens with.
var oggCodecs = []struct {
	prefix string
	kind   string
}{
	{"OpusHead", AudioOgg},
	{"\x01vorbis", AudioOgg},
	{"\x7FFLAC", AudioOgg},
	{"Speex   ", AudioOgg},
	{"\x80theora", VideoOgg},
}

// activeTypes are the content types a browser executes when it renders a
// response of that type: served from the studio's origin, their script
// would run as the studio's own.
var activeTypes = map[string]bool{
	"text/html":                true,
	"application/xhtml+xml":    true,
	"image/svg+xml":            true,
	"text/xml":                 true,
	"application/xml":          true,
	"text/javascript":          true,
	"application/javascript":   true,
	"application/x-javascript": true,
}

// IsActive reports whether a browser would execute content of type m,
// parameters and case aside: HTML, JavaScript, and XML of any kind, since a
// browser renders every `+xml` type as an XML document and runs the XHTML
// script it carries. Every attachment a run serves inline is checked
// against it, whoever produced the file.
func IsActive(m string) bool {
	base, _, err := mime.ParseMediaType(m)
	if err != nil {
		base, _, _ = strings.Cut(m, ";")
		base = strings.ToLower(strings.TrimSpace(base))
	}
	return activeTypes[base] || strings.HasSuffix(base, "+xml")
}

// Detect reads the size bytes r holds. filename is read only to choose
// among the legacy Office types of an OLE2 file. The error is an I/O
// failure of r; bytes that do not parse as the container they start like
// are not an error, they keep the base type.
func Detect(r io.ReaderAt, size int64, filename string) (Result, error) {
	head, err := readAt(r, 0, min(size, headLen))
	if err != nil {
		return Result{}, fmt.Errorf("mimesniff: read head: %w", err)
	}
	sniffed := http.DetectContentType(head)
	kind, err := refine(r, size, filename, head, sniffed)
	if err != nil {
		return Result{}, err
	}
	return Result{MIME: kind, Sniffed: sniffed}, nil
}

// refine names what the base type stops short of, or returns the base.
func refine(r io.ReaderAt, size int64, filename string, head []byte, base string) (string, error) {
	switch {
	case bytes.HasPrefix(head, rtfMagic):
		return RTF, nil
	case base == "application/x-gzip":
		// The IANA name, which an allowlist and a browser both use.
		return Gzip, nil
	case base == Zip:
		return zipKind(r, size)
	case base == Ogg:
		return oggKind(head), nil
	case base == OctetStream && bytes.HasPrefix(head, ole2Magic):
		if kind, ok := oleByExtension[strings.ToLower(filepath.Ext(filename))]; ok {
			return kind, nil
		}
		return OctetStream, nil
	case base == OctetStream && len(head) >= 262 && bytes.Equal(head[257:262], tarMagic):
		return Tar, nil
	case strings.HasPrefix(base, "text/plain"):
		return textKind(base, filename), nil
	}
	return base, nil
}

// textKind names plain text by its extension, keeping the charset the
// sniff read for a text/* type.
func textKind(base, filename string) string {
	kind, ok := textByExtension[strings.ToLower(filepath.Ext(filename))]
	if !ok {
		return base
	}
	if _, params, err := mime.ParseMediaType(base); err == nil && strings.HasPrefix(kind, "text/") {
		if charset := params["charset"]; charset != "" {
			return mime.FormatMediaType(kind, map[string]string{"charset": charset})
		}
	}
	return kind
}

// Match reports whether content type m matches one of patterns, each a
// `type/subtype` with `*` for a whole segment (`image/*`, `*/*`).
// Parameters and case are ignored on both sides. It is how an upload
// allowlist and an attachment's accept_mime judge a name Detect read.
func Match(m string, patterns []string) bool {
	typ, sub := splitType(m)
	if typ == "" {
		return false
	}
	for _, pattern := range patterns {
		ptyp, psub := splitType(pattern)
		if ptyp == "" || (ptyp != "*" && ptyp != typ) {
			continue
		}
		if psub == "*" || psub == sub {
			return true
		}
	}
	return false
}

// splitType returns the lower-cased type and subtype of m, parameters
// aside, or two empty strings when m is not `type/subtype`.
func splitType(m string) (string, string) {
	base, _, _ := strings.Cut(m, ";")
	typ, sub, ok := strings.Cut(strings.ToLower(strings.TrimSpace(base)), "/")
	if !ok || typ == "" || sub == "" {
		return "", ""
	}
	return typ, sub
}

// oggKind reads the first page: its 27-byte header, then one byte per
// segment, then the first packet, which names the codec.
func oggKind(head []byte) string {
	if len(head) < 27 {
		return Ogg
	}
	packet := head[min(27+int(head[26]), len(head)):]
	for _, c := range oggCodecs {
		if bytes.HasPrefix(packet, []byte(c.prefix)) {
			return c.kind
		}
	}
	return Ogg
}

// officeParts are the Office Open XML families, by the main part the
// package carries and the VBA project a macro-enabled one adds beside it.
var officeParts = []struct{ main, macros, plain, macro string }{
	{"word/document.xml", "word/vbaproject.bin", DOCX, DOCM},
	{"xl/workbook.xml", "xl/vbaproject.bin", XLSX, XLSM},
	{"ppt/presentation.xml", "ppt/vbaproject.bin", PPTX, PPTM},
}

// macroMarkers are the content types a package declares when it carries
// macros: a macro-enabled main part, a VBA project wherever it is stored,
// an Excel 4.0 macro sheet. Matched in the lower-cased declaration.
var macroMarkers = [][]byte{
	[]byte("macroenabled"),
	[]byte("application/vnd.ms-office.vbaproject"),
	[]byte("macrosheet+xml"),
}

// zipKind names the document a ZIP holds from its central directory, or
// returns Zip when it holds none Detect knows, or when the directory is
// not one Detect reads within its bounds.
func zipKind(r io.ReaderAt, size int64) (string, error) {
	dir, err := readCentralDirectory(r, size)
	if err != nil || dir == nil {
		return Zip, err
	}
	if kind, err := opendocumentKind(r, size, dir); err != nil || kind != "" {
		return kind, err
	}
	contentTypes, ok := dir.entries["[content_types].xml"]
	if !ok {
		return Zip, nil
	}
	for _, part := range officeParts {
		if !dir.names[part.main] {
			continue
		}
		if dir.names[part.macros] {
			return part.macro, nil
		}
		// The package's own declaration says whether it carries macros:
		// a VBA project need not sit under its usual name, and an Excel
		// 4.0 macro sheet has none at all.
		declared, err := entryData(r, size, contentTypes, maxContentTypesBytes)
		if err != nil || declared == nil {
			// Unreadable within the bounds: not a package Detect can vouch
			// for, so it stays the archive it is.
			return Zip, err
		}
		lower := bytes.ToLower(declared)
		for _, marker := range macroMarkers {
			if bytes.Contains(lower, marker) {
				return part.macro, nil
			}
		}
		return part.plain, nil
	}
	return Zip, nil
}

// zipEntry is what Detect keeps of a central-directory record it reads
// the data of.
type zipEntry struct {
	method         uint16
	compressedSize uint32
	localOffset    uint32
}

// centralDirectory is what Detect keeps of a ZIP's listing: the names it
// looks up, lower-cased ASCII (OOXML part names compare
// case-insensitively), and the records of the two entries it reads.
type centralDirectory struct {
	names   map[string]bool
	entries map[string]zipEntry
}

// readCentralDirectory reads the listing the end-of-central-directory
// record points to. It returns nil, with no error, for anything Detect
// does not read: no such record, a directory past the bounds, or a record
// that does not parse. archive/zip is not used because it walks directory
// records until one fails to parse, whatever count the archive declares,
// and keeps every one: its memory follows the file size.
func readCentralDirectory(r io.ReaderAt, size int64) (*centralDirectory, error) {
	const eocdLen = 22
	if size < eocdLen {
		return nil, nil
	}
	tailLen := min(size, eocdLen+0xFFFF)
	tail, err := readAt(r, size-tailLen, tailLen)
	if err != nil {
		return nil, fmt.Errorf("mimesniff: read zip end record: %w", err)
	}
	eocd := -1
	for i := len(tail) - eocdLen; i >= 0; i-- {
		if string(tail[i:i+4]) != "PK\x05\x06" {
			continue
		}
		commentLen := int(binary.LittleEndian.Uint16(tail[i+20:]))
		if i+eocdLen+commentLen <= len(tail) {
			eocd = i
			break
		}
	}
	if eocd < 0 {
		return nil, nil
	}
	end := tail[eocd:]
	count := binary.LittleEndian.Uint16(end[10:])
	dirSize := binary.LittleEndian.Uint32(end[12:])
	dirOffset := binary.LittleEndian.Uint32(end[16:])
	// ZIP64 marks these fields 0xFFFF / 0xFFFFFFFF: past the bounds, so an
	// archive that needs it is not read. An office document never does.
	if dirSize > maxDirectoryBytes || int(count) > maxDirectoryEntries {
		return nil, nil
	}
	endOffset := size - tailLen + int64(eocd)
	if int64(dirOffset)+int64(dirSize) > endOffset {
		return nil, nil
	}
	raw, err := readAt(r, int64(dirOffset), int64(dirSize))
	if err != nil {
		return nil, fmt.Errorf("mimesniff: read zip central directory: %w", err)
	}
	dir := &centralDirectory{names: map[string]bool{}, entries: map[string]zipEntry{}}
	const recordLen = 46
	p := 0
	for range int(count) {
		if p+recordLen > len(raw) || string(raw[p:p+4]) != "PK\x01\x02" {
			return nil, nil
		}
		nameLen := int(binary.LittleEndian.Uint16(raw[p+28:]))
		extraLen := int(binary.LittleEndian.Uint16(raw[p+30:]))
		commentLen := int(binary.LittleEndian.Uint16(raw[p+32:]))
		next := p + recordLen + nameLen + extraLen + commentLen
		if next > len(raw) {
			return nil, nil
		}
		if nameLen <= maxNameBytes {
			name := raw[p+recordLen : p+recordLen+nameLen]
			key := asciiLower(name)
			dir.names[key] = true
			// `mimetype` is matched as written (ODF and EPUB spell it so);
			// the content-types part case-insensitively, like every part.
			if string(name) == "mimetype" || key == "[content_types].xml" {
				dir.entries[key] = zipEntry{
					method:         binary.LittleEndian.Uint16(raw[p+10:]),
					compressedSize: binary.LittleEndian.Uint32(raw[p+20:]),
					localOffset:    binary.LittleEndian.Uint32(raw[p+42:]),
				}
			}
		}
		p = next
	}
	return dir, nil
}

// asciiLower lower-cases A-Z only: a part name is compared byte for byte
// otherwise, and invalid UTF-8 is not re-encoded on the way.
func asciiLower(name []byte) string {
	out := make([]byte, len(name))
	for i, c := range name {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return string(out)
}

// opendocumentKind reads the `mimetype` entry OpenDocument and EPUB put
// first in the archive, stored uncompressed. It returns "" when the
// archive does not start that way or names a type outside the closed set.
// The closed set is the guard: bytes read from a compressed entry or a
// malformed local header are never one of its media types.
func opendocumentKind(r io.ReaderAt, size int64, dir *centralDirectory) (string, error) {
	entry, ok := dir.entries["mimetype"]
	if !ok || entry.localOffset != 0 {
		return "", nil
	}
	// Read raw, whatever the method: a compressed value is no media type.
	entry.method = 0
	value, err := entryData(r, size, entry, maxMimetypeBytes)
	if err != nil || value == nil {
		return "", err
	}
	if kind := strings.TrimSpace(string(value)); opendocumentTypes[kind] {
		return kind, nil
	}
	return "", nil
}

// entryData returns the content of a stored or deflated entry, or nil when
// it is neither, or bigger than max compressed or inflated, or does not
// inflate. The sizes come from the central directory: a writer that
// streams an entry leaves them zero in its local header.
func entryData(r io.ReaderAt, size int64, e zipEntry, max int64) ([]byte, error) {
	if int64(e.compressedSize) > max || (e.method != 0 && e.method != 8) {
		return nil, nil
	}
	const localLen = 30
	headerOffset := int64(e.localOffset)
	if headerOffset+localLen > size {
		return nil, nil
	}
	local, err := readAt(r, headerOffset, localLen)
	if err != nil {
		return nil, fmt.Errorf("mimesniff: read zip local header: %w", err)
	}
	dataOffset := headerOffset + localLen +
		int64(binary.LittleEndian.Uint16(local[26:])) +
		int64(binary.LittleEndian.Uint16(local[28:]))
	if dataOffset+int64(e.compressedSize) > size {
		return nil, nil
	}
	data, err := readAt(r, dataOffset, int64(e.compressedSize))
	if err != nil {
		return nil, fmt.Errorf("mimesniff: read zip entry: %w", err)
	}
	if e.method == 0 {
		return data, nil
	}
	inflated, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(data)), max+1))
	if err != nil || int64(len(inflated)) > max {
		return nil, nil
	}
	return inflated, nil
}

// readAt reads exactly n bytes at off. Every caller has checked off+n
// against the size it was given, so a short read is r failing, not the
// file ending.
func readAt(r io.ReaderAt, off, n int64) ([]byte, error) {
	buf := make([]byte, n)
	got, err := r.ReadAt(buf, off)
	if int64(got) == n {
		return buf, nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return nil, err
}
