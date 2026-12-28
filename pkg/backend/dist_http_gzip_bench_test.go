package backend

import (
	"bytes"
	"compress/gzip"
	"io"
	"testing"
)

// BenchmarkDistHTTPTransport_CompressBody measures compressing one
// replication body of a few kilobytes, the size the option is meant for.
func BenchmarkDistHTTPTransport_CompressBody(b *testing.B) {
	transport := &DistHTTPTransport{compressionThreshold: 256}
	payload := bytes.Repeat([]byte(`{"key":"user:1234","value":"some cached document body"}`), 80) // ~4.4 KiB

	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))

	for b.Loop() {
		body, gzipped, err := transport.maybeGzip(payload)
		if err != nil || !gzipped {
			b.Fatalf("compress: gzipped=%v err=%v", gzipped, err)
		}

		_, _ = io.Copy(io.Discard, body)
	}
}

// A compressed body must decompress to exactly what went in, however
// many bodies the compressor behind it has already produced.
func TestMaybeGzip_RoundTripsEveryBody(t *testing.T) {
	t.Parallel()

	transport := &DistHTTPTransport{compressionThreshold: 16}

	for round := range 50 {
		payload := bytes.Repeat([]byte{byte('a' + round%26)}, 100+round*37)

		body, gzipped, err := transport.maybeGzip(payload)
		if err != nil || !gzipped {
			t.Fatalf("round %d: gzipped=%v err=%v", round, gzipped, err)
		}

		reader, err := gzip.NewReader(body)
		if err != nil {
			t.Fatalf("round %d: not a gzip stream: %v", round, err)
		}

		got, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("round %d: read: %v", round, err)
		}

		if !bytes.Equal(got, payload) {
			t.Fatalf("round %d: %d bytes came back, want the %d that went in", round, len(got), len(payload))
		}
	}

	// At or under the threshold the bytes go out as they are.
	small := []byte("0123456789abcdef")

	body, gzipped, err := transport.maybeGzip(small)
	if err != nil || gzipped {
		t.Fatalf("a body at the threshold was compressed: gzipped=%v err=%v", gzipped, err)
	}

	got, err := io.ReadAll(body)
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("a body under the threshold changed on the way: %q (%v)", got, err)
	}
}
