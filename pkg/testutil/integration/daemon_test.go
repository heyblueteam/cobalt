//go:build integration

package integration

import "testing"

func TestDecodeSSEDataPreservesChunkBoundaries(t *testing.T) {
	raw := []byte("id: 4\ndata: one\ndata: tw\n\n" +
		"id: 8\ndata: o\ndata: \n\n" +
		": keepalive\n\n" +
		"id: 11\ndata: end\n\n")
	if got, want := decodeSSEData(raw), "one\ntwo\nend"; got != want {
		t.Fatalf("decodeSSEData = %q, want %q", got, want)
	}
}
