package cli

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/creack/pty"
)

type downloadWriter func([]byte) (int, error)

func (w downloadWriter) Write(b []byte) (int, error) { return w(b) }

func TestRemoteDownloadBeyondJSONResponseLimit(t *testing.T) {
	const size = 16 << 20
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var block [32 << 10]byte
		for i := 0; i < size; i += len(block) {
			_, _ = w.Write(block[:])
		}
		_, _ = w.Write([]byte{0xff})
	}))
	defer srv.Close()
	var count int
	var last byte
	p := &Printer{W: downloadWriter(func(b []byte) (int, error) {
		count += len(b)
		if len(b) != 0 {
			last = b[len(b)-1]
		}
		return len(b), nil
	})}
	c := NewRemoteClientFor(RemoteConfig{BaseURL: srv.URL})
	if err := RemoteDownload(t.Context(), c, p, "/archive"); err != nil {
		t.Fatal(err)
	}
	if count != size+1 || last != 0xff {
		t.Fatalf("downloaded %d bytes, want %d including the final marker", count, size+1)
	}
}

func TestRemoteDownloadReportsPartialTransfer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/truncated" {
			w.Header().Set("Content-Length", "100")
		}
		_, _ = w.Write([]byte("payload"))
	}))
	defer srv.Close()
	c := NewRemoteClientFor(RemoteConfig{BaseURL: srv.URL})
	for _, tc := range []struct {
		path string
		out  io.Writer
		want error
	}{
		{"/truncated", io.Discard, io.ErrUnexpectedEOF},
		{"/short", downloadWriter(func(b []byte) (int, error) { return len(b) - 1, nil }), io.ErrShortWrite},
		{"/closed", downloadWriter(func([]byte) (int, error) { return 0, io.ErrClosedPipe }), io.ErrClosedPipe},
	} {
		if err := RemoteDownload(t.Context(), c, &Printer{W: tc.out}, tc.path); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.path, err, tc.want)
		}
	}
}

func TestRemoteDownloadRefusesTerminal(t *testing.T) {
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal here: %v", err)
	}
	defer master.Close()
	defer tty.Close()
	for _, mode := range []OutputFormat{OutputHuman, OutputJSON} {
		p := &Printer{W: tty, Format: mode}
		err := RemoteDownload(t.Context(), &RemoteClient{}, p, "/archive")
		if !errors.Is(err, ErrUserInput) || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("mode %d: want a refusal explaining redirection, got %v", mode, err)
		}
	}
}

func TestRemoteDownloadRequiresCompleteResponse(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNoContent, http.StatusPartialContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				if status == http.StatusPartialContent {
					_, _ = w.Write([]byte("part"))
				}
			}))
			defer srv.Close()
			c := NewRemoteClientFor(RemoteConfig{BaseURL: srv.URL})
			for _, mode := range []OutputFormat{OutputHuman, OutputJSON} {
				var out strings.Builder
				err := RemoteDownload(t.Context(), c, &Printer{W: &out, Format: mode}, "/archive")
				if err == nil || out.Len() != 0 {
					t.Errorf("status %d in mode %d: error %v and %d output bytes, want a refusal before output", status, mode, err, out.Len())
				}
			}
		})
	}
}

func TestRemoteDownloadRejectsUnsolicitedRange(t *testing.T) {
	for name, values := range map[string][]string{
		"single":    {"bytes 0-0/5"},
		"empty":     {""},
		"duplicate": {"", "bytes 0-0/5"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, value := range values {
					w.Header().Add("Content-Range", value)
				}
				_, _ = w.Write([]byte("x"))
			}))
			defer srv.Close()
			c := NewRemoteClientFor(RemoteConfig{BaseURL: srv.URL})
			var out strings.Builder
			if err := RemoteDownload(t.Context(), c, &Printer{W: &out}, "/archive"); err == nil || out.Len() != 0 {
				t.Fatalf("unsolicited partial response: %v, %d output bytes", err, out.Len())
			}
		})
	}
}
