// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: Copyright The AILERON Gateway Authors

package compression

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
)

// newBrotliWriterPool returns a new instance of
// brotli.Writer pool.
// Panics occurs when an invalid level was given as an argument.
func newBrotliWriterPool(level int) sync.Pool {
	return sync.Pool{
		New: func() any {
			w := brotli.NewWriterLevel(io.Discard, level)
			return resettableWriter(w)
		},
	}
}

// newGzipWriterPool returns a new instance of
// gzip.Writer pool.
// Given level must be a valid value otherwise
// the pool returns nil writer.
func newGzipWriterPool(level int) sync.Pool {
	return sync.Pool{
		New: func() any {
			// No errors are expected because we know the
			// level is valid value.
			w, _ := gzip.NewWriterLevel(io.Discard, level)
			return resettableWriter(w)
		},
	}
}

// resettableWriter is a writer that can
// reset the internal io.Writer.
// Both gzip.Writer and brotli.Writer satisfy
// this resettableWriter interface.
type resettableWriter interface {
	io.WriteCloser
	Reset(io.Writer)
	Flush() error
}

// compressionWriter compress the response data written to the embedded http.ResponseWriter.
type compressionWriter struct {
	http.ResponseWriter
	flush func() error

	// pool is the pool of compression writers (gzip or brotli).
	// A writer is taken from the pool only when the response is actually
	// compressed, and returned to the pool by close.
	pool *sync.Pool

	// writer is the compression writer obtained from the pool.
	// It is nil until initialize decides to compress the response.
	writer resettableWriter

	// encoding is the compression type string
	// that should be go in the Content-Encoding
	// response header. Currently "gzip" or "br".
	encoding string

	// mimes is the list of MIME types that should be compressed.
	// Compression is skipped when the Content-Type of the response is included in this list.
	// Checkout the link below for all official MIME types.
	// 	- https://www.iana.org/assignments/media-types/media-types.xhtml
	mimes []string

	// minimumSize is the minimum byte size of response body to be compressed.
	// Response bodies that are smaller than this value won't be compressed.
	// Note that compressing small object (~1kB) could be larger than the original size.
	minimumSize int64

	// initialized is the flag to hold if this writer was initialized or not.
	// This flag is set to true when the initialize() method was called.
	initialized bool

	// shouldSkip is the flag to skip compression.
	// This flag will be initialized in initialize().
	shouldSkip bool
}

// initialize initializes this writer and wrapped HTTP response.
func (w *compressionWriter) initialize(statusCode int) {
	w.initialized = true
	wh := w.Header()

	if statusCode < 200 || statusCode == 204 || statusCode == 304 {
		w.shouldSkip = true        // Body is not allowed for these status code.
		wh.Del("Content-Encoding") // Delete just in case.
		return
	}

	// Minimum size checks are only applied for responses with non-zero content length.
	if length := wh.Get("Content-Length"); length != "" {
		if size, _ := strconv.ParseInt(length, 10, 64); size == 0 || size < w.minimumSize {
			w.shouldSkip = true // Response body too small.
			return
		}
	}

	m, _, _ := mime.ParseMediaType(wh.Get("Content-Type"))
	if !slices.Contains(w.mimes, m) {
		w.shouldSkip = true // Not a target mime.
		return
	}

	ce := wh.Get("Content-Encoding")
	if ce != "" {
		// Skip if already compressed.
		if strings.Contains(ce, gzipEncoding) || strings.Contains(ce, brotliEncoding) ||
			strings.Contains(ce, "deflate") || strings.Contains(ce, "compress") || strings.Contains(ce, "zstd") {
			w.shouldSkip = true
			return
		}
		ce = ce + "," + w.encoding
	} else {
		ce = w.encoding
	}

	wh.Set("Content-Encoding", ce) // Set the encoding by replacing existing one.
	wh.Del("Content-Length")       // Delete Content-Length because the content will be compressed.

	w.writer = w.pool.Get().(resettableWriter)
	w.writer.Reset(w.ResponseWriter)
}

// WriteHeader writes response status to the response write.
// Response header and compression writer will be initialized
// before writing the status code into the internal response writer.
func (w *compressionWriter) WriteHeader(statusCode int) {
	if !w.initialized {
		w.initialize(statusCode) // Initialize writer and response headers.
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

// Write write data into this
// Calling this method initialize this compressionWriter.
// Written data will be compressed when skip=false.
func (w *compressionWriter) Write(data []byte) (int, error) {
	// Do not write nil data because compressing empty byte won't be 0 bytes.
	// For example, compressing empty string "" becomes "H4sIAAAAAAAAAwMAAAAAAAAAAAA=".
	if len(data) == 0 {
		return 0, nil
	}

	if !w.initialized {
		w.initialize(http.StatusOK) // Initialize writer and response headers.
	}
	if w.shouldSkip {
		return w.ResponseWriter.Write(data)
	}
	return w.writer.Write(data)
}

// Unwrap returns the underlying http.ResponseWriter.
// [net/http.ResponseController] uses this method to access
// features such as Hijack and SetWriteDeadline of the underlying writer.
func (w *compressionWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Flush flushes the internal compression writer.
// [net/http.ResponseController].Flush supports this signature.
func (w *compressionWriter) Flush() {
	if !w.initialized {
		// Flushing before WriteHeader implicitly sends status 200.
		w.initialize(http.StatusOK)
	}
	if w.writer != nil {
		_ = w.writer.Flush()
	}
	if w.flush != nil {
		_ = w.flush()
	}
}

// FlushError flushes the internal compression writer.
// [net/http.ResponseController].Flush supports this signature.
func (w *compressionWriter) FlushError() error {
	if !w.initialized {
		// Flushing before WriteHeader implicitly sends status 200.
		w.initialize(http.StatusOK)
	}
	if w.writer != nil {
		if err := w.writer.Flush(); err != nil {
			return err
		}
	}
	if w.flush != nil {
		return w.flush()
	}
	return nil
}

// close closes the internal compression writer, if any,
// and returns it to the pool.
func (w *compressionWriter) close() error {
	if w.writer == nil {
		return nil
	}
	err := w.writer.Close()
	w.writer.Reset(io.Discard) // Release the reference to the ResponseWriter.
	w.pool.Put(w.writer)
	w.writer = nil
	return err
}

func flushFunc(rw http.ResponseWriter) func() error {
	for {
		switch t := rw.(type) {
		case interface{ FlushError() error }:
			return t.FlushError
		case interface{ Flush() error }:
			return t.Flush
		case http.Flusher:
			return func() error {
				t.Flush()
				return nil
			}
		}
		if uw, ok := rw.(interface{ Unwrap() http.ResponseWriter }); ok {
			rw = uw.Unwrap()
			continue
		}
		return nil
	}
}
