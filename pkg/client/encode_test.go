package client

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

// decodedBatchPut is the batch-put request as the server reads it.
type decodedBatchPut struct {
	Items []struct {
		Key           string `json:"key"`
		Value         string `json:"value"`
		ValueEncoding string `json:"value_encoding"`
		TTLMs         *int64 `json:"ttl_ms"`
	} `json:"items"`
}

// TestEncodeBatchPut_IsTheWireShape pins the hand-written request body
// against a JSON decoder: every key comes back as it went in, whatever
// characters it holds, every value decodes to the same bytes, and a TTL
// is present exactly when the item has one.
func TestEncodeBatchPut_IsTheWireShape(t *testing.T) {
	t.Parallel()

	items := []BatchSetItem{
		{Key: "plain", Value: []byte("value"), TTL: time.Minute},
		{Key: `quote " backslash \ slash /`, Value: []byte{0, 1, 2, 0xff}},
		{Key: "line\nbreak\ttab\x00nul", Value: nil, TTL: 500 * time.Microsecond},
		{Key: "café/naïve", Value: []byte{}, TTL: -time.Second},
		{Key: "<html>&amp;", Value: bytes.Repeat([]byte("x"), 70_000), TTL: 1500 * time.Microsecond},
		{Key: strings.Repeat("long-key-", 200), Value: []byte("v"), TTL: time.Duration(math.MaxInt64)},
		{Key: "", Value: []byte("an empty key is the server's to refuse")},
	}

	wantTTL := []int64{60_000, 0, 1, 0, 2, maxTTLMillis, 0}

	encoded, err := encodeBatchPut(items)
	if err != nil {
		t.Fatalf("encodeBatchPut: %v", err)
	}

	var decoded decodedBatchPut

	err = json.Unmarshal(encoded, &decoded)
	if err != nil {
		t.Fatalf("the body is not valid JSON: %v\n%s", err, encoded)
	}

	if len(decoded.Items) != len(items) {
		t.Fatalf("the body holds %d items, want %d", len(decoded.Items), len(items))
	}

	for i, item := range decoded.Items {
		value, decodeErr := base64.StdEncoding.DecodeString(item.Value)
		if decodeErr != nil || !bytes.Equal(value, items[i].Value) || item.ValueEncoding != "base64" {
			t.Errorf("item %d: value did not survive: %v (encoding %q)", i, decodeErr, item.ValueEncoding)
		}

		if item.Key != items[i].Key {
			t.Errorf("item %d: key %q came back as %q", i, items[i].Key, item.Key)
		}

		switch {
		case wantTTL[i] == 0 && item.TTLMs != nil:
			t.Errorf("item %d: a ttl_ms of %d was sent for an item that does not expire", i, *item.TTLMs)
		case wantTTL[i] != 0 && (item.TTLMs == nil || *item.TTLMs != wantTTL[i]):
			t.Errorf("item %d: ttl_ms = %v, want %d", i, item.TTLMs, wantTTL[i])
		default:
		}
	}
}

// TestEncodeBatchPut_FillsOneBuffer pins that the body is built in the
// buffer sized for it, for values large and small: outgrowing it would
// copy every value already written.
func TestEncodeBatchPut_FillsOneBuffer(t *testing.T) {
	t.Parallel()

	items := make([]BatchSetItem, 0, 64)
	sized := len(batchPutOpen) + len(batchPutClose)

	for i := range 64 {
		item := BatchSetItem{
			Key:   strings.Repeat("k", i),
			Value: bytes.Repeat([]byte("v"), i*100),
			TTL:   time.Duration(i) * time.Hour,
		}

		items = append(items, item)

		sized += batchPutItemOverhead + len(item.Key) + base64.StdEncoding.EncodedLen(len(item.Value))
	}

	encoded, err := encodeBatchPut(items)
	if err != nil {
		t.Fatalf("encodeBatchPut: %v", err)
	}

	// A buffer that had to grow has a capacity the runtime chose.
	if cap(encoded) != sized || len(encoded) > sized {
		t.Errorf("the body is %d bytes in a buffer of %d, want it to fit the %d it was sized for", len(encoded), cap(encoded), sized)
	}
}

// TestEncodeBatchPut_EveryKeyByteIsValidJSON pins the key encoding one
// byte at a time: whatever a key holds, the body stays valid JSON, and
// every ASCII character comes back as it went in.
func TestEncodeBatchPut_EveryKeyByteIsValidJSON(t *testing.T) {
	t.Parallel()

	const ascii = 0x80

	for b := range 256 {
		key := string([]byte{'k', byte(b), 'k'})

		encoded, err := encodeBatchPut([]BatchSetItem{{Key: key}})
		if err != nil {
			t.Fatalf("byte %#x: %v", b, err)
		}

		var decoded decodedBatchPut

		err = json.Unmarshal(encoded, &decoded)
		if err != nil || len(decoded.Items) != 1 {
			t.Fatalf("byte %#x: the body is not valid JSON: %v\n%s", b, err, encoded)
		}

		if b < ascii && decoded.Items[0].Key != key {
			t.Errorf("byte %#x: key %q came back as %q", b, key, decoded.Items[0].Key)
		}
	}
}
