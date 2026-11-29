package httpserver

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/service"
)

// rawContentType sets the media type of a raw response. It is repeated in
// X-Sourcegraph-Content-Type, which a proxy that relabels Content-Type keeps,
// and nosniff stops a browser from guessing another type.
func rawContentType(h http.Header, mediaType string) {
	h.Set("Content-Type", mediaType)
	h.Set("X-Sourcegraph-Content-Type", mediaType)
	h.Set("X-Content-Type-Options", "nosniff")
}

// writeRawFile sends one file's bytes as application/octet-stream with its
// object ID, commit and kind (file or symlink) in headers.
func writeRawFile(w http.ResponseWriter, f gitstore.RawFile) {
	h := w.Header()
	rawContentType(h, "application/octet-stream")
	h.Set("Content-Length", strconv.Itoa(len(f.Data)))
	h.Set("X-Sourcegraph-Blob-OID", f.BlobOID)
	h.Set("X-Sourcegraph-Commit", f.Commit)
	h.Set("X-Sourcegraph-Kind", f.Kind)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.Data)
}

// RawFramesContentType is the media type of a raw batch: a JSON line
// {"Commit","Count"}, then per path a JSON header line followed by exactly
// Size bytes ({"Path","Kind","BlobOID","Size"}), or a JSON line with
// {"Path","Error":{"Code","Message"}} and no bytes.
const RawFramesContentType = "application/vnd.sourcegraph.raw-frames"

type rawFrameError struct {
	Code    string
	Message string
}

type rawFrameHeader struct {
	Path    string
	Kind    string         `json:",omitempty"`
	BlobOID string         `json:",omitempty"`
	Size    *int           `json:",omitempty"`
	Error   *rawFrameError `json:",omitempty"`
}

func writeRawFrames(w http.ResponseWriter, commit string, items []service.RawItem) {
	rawContentType(w.Header(), RawFramesContentType)
	w.Header().Set("X-Sourcegraph-Commit", commit)
	w.WriteHeader(http.StatusOK)
	line := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write(append(b, '\n'))
	}
	line(map[string]any{"Commit": commit, "Count": len(items)})
	for _, it := range items {
		if it.Err != nil {
			line(rawFrameHeader{Path: it.Path, Error: &rawFrameError{Code: it.Err.Code, Message: it.Err.Message}})
			continue
		}
		size := len(it.Data)
		line(rawFrameHeader{Path: it.Path, Kind: it.Kind, BlobOID: it.BlobOID, Size: &size})
		_, _ = w.Write(it.Data)
	}
}
