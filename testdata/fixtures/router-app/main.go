package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed identity.txt
var identityFile string

//go:embed ready.txt
var readyFile string

func main() {
	identity := strings.TrimSpace(identityFile)
	ready := strings.TrimSpace(readyFile) == "true"
	barriers := newHoldBarriers()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /identity", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintln(w, identity)
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if !ready {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintln(w, "not ready")
			return
		}
		fmt.Fprintln(w, "ready")
	})
	mux.HandleFunc("GET /hold", func(w http.ResponseWriter, r *http.Request) {
		barrierName := r.URL.Query().Get("barrier")
		if barrierName != "" && !validBarrierName(barrierName) {
			http.Error(w, "invalid barrier", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "holding %s\n", identity)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if barrierName == "" {
			delay := boundedInt(r.URL.Query().Get("ms"), 250, 1, 10_000)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Duration(delay) * time.Millisecond):
			}
		} else {
			select {
			case <-r.Context().Done():
				return
			case <-barriers.wait(barrierName):
			}
		}
		fmt.Fprintf(w, "released %s\n", identity)
	})
	mux.HandleFunc("GET /ordinary", func(w http.ResponseWriter, r *http.Request) {
		barrierName := r.URL.Query().Get("barrier")
		if !validBarrierName(barrierName) {
			http.Error(w, "invalid barrier", http.StatusBadRequest)
			return
		}
		prefix := "holding ordinary " + identity + "\n"
		suffix := "released ordinary " + identity + "\n"
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(prefix)+len(suffix)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, prefix)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-barriers.wait(barrierName):
		}
		_, _ = io.WriteString(w, suffix)
	})
	mux.HandleFunc("GET /release", func(w http.ResponseWriter, r *http.Request) {
		barrierName := r.URL.Query().Get("barrier")
		if !validBarrierName(barrierName) {
			http.Error(w, "invalid barrier", http.StatusBadRequest)
			return
		}
		barriers.release(barrierName)
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "released barrier %s on %s\n", barrierName, identity)
	})
	mux.HandleFunc("GET /barrier", func(w http.ResponseWriter, r *http.Request) {
		barrierName := r.URL.Query().Get("barrier")
		if !validBarrierName(barrierName) {
			http.Error(w, "invalid barrier", http.StatusBadRequest)
			return
		}
		if !barriers.entered(barrierName) {
			http.Error(w, "not entered", http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, "entered barrier %s on %s\n", barrierName, identity)
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, r *http.Request) {
		count := boundedInt(r.URL.Query().Get("count"), 3, 1, 20)
		w.Header().Set("Content-Type", "text/plain")
		for i := range count {
			fmt.Fprintf(w, "%s:%d\n", identity, i)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) {
		barrierName := r.URL.Query().Get("barrier")
		if !validBarrierName(barrierName) {
			http.Error(w, "invalid barrier", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		fmt.Fprintf(w, "data: holding %s\n\n", identity)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
			return
		case <-barriers.wait(barrierName):
		}
		fmt.Fprintf(w, "data: released %s\n\n", identity)
	})
	mux.HandleFunc("GET /dns", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("name")
		if !validDNSName(name) {
			http.Error(w, "invalid DNS name", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		addresses, err := net.DefaultResolver.LookupHost(ctx, name)
		result := dnsLookupResult{Name: name, Addresses: addresses}
		if err != nil {
			var dnsErr *net.DNSError
			if errors.As(err, &dnsErr) {
				result.NXDOMAIN = dnsErr.IsNotFound
				result.Timeout = dnsErr.IsTimeout
				result.Temporary = dnsErr.IsTemporary
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			log.Printf("encode DNS result: %v", err)
		}
	})
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		serveWebSocket(w, r, identity)
	})

	server := &http.Server{
		Addr:              ":8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}

type dnsLookupResult struct {
	Name      string   `json:"name"`
	Addresses []string `json:"addresses,omitempty"`
	NXDOMAIN  bool     `json:"nxdomain"`
	Timeout   bool     `json:"timeout"`
	Temporary bool     `json:"temporary"`
}

type holdBarrier struct {
	released    chan struct{}
	entered     chan struct{}
	releaseOnce sync.Once
	enterOnce   sync.Once
}

type holdBarriers struct {
	mu      sync.Mutex
	barrier map[string]*holdBarrier
}

func newHoldBarriers() *holdBarriers {
	return &holdBarriers{barrier: make(map[string]*holdBarrier)}
}

func (b *holdBarriers) get(name string) *holdBarrier {
	b.mu.Lock()
	defer b.mu.Unlock()
	barrier := b.barrier[name]
	if barrier == nil {
		barrier = &holdBarrier{released: make(chan struct{}), entered: make(chan struct{})}
		b.barrier[name] = barrier
	}
	return barrier
}

func (b *holdBarriers) wait(name string) <-chan struct{} {
	barrier := b.get(name)
	barrier.enterOnce.Do(func() { close(barrier.entered) })
	return barrier.released
}

func (b *holdBarriers) release(name string) {
	barrier := b.get(name)
	barrier.releaseOnce.Do(func() { close(barrier.released) })
}

func (b *holdBarriers) entered(name string) bool {
	select {
	case <-b.get(name).entered:
		return true
	default:
		return false
	}
}

func validBarrierName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func validDNSName(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for _, r := range name {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func boundedInt(raw string, fallback, min, max int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n < min || n > max {
		return fallback
	}
	return n
}

func serveWebSocket(w http.ResponseWriter, r *http.Request, identity string) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing websocket key", http.StatusBadRequest)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if err := rw.Flush(); err != nil {
		return
	}

	opcode, payload, err := readFrame(rw.Reader)
	if err != nil || opcode == 0x8 {
		return
	}
	if opcode == 0x9 {
		opcode = 0xA
	} else {
		opcode = 0x1
		payload = []byte(identity + ":" + string(payload))
	}
	_ = writeFrame(rw.Writer, opcode, payload)
	_ = rw.Flush()
}

func readFrame(r *bufio.Reader) (byte, []byte, error) {
	header := make([]byte, 2)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	opcode := header[0] & 0x0f
	masked := header[1]&0x80 != 0
	length := uint64(header[1] & 0x7f)
	switch length {
	case 126:
		var n uint16
		if err := binary.Read(r, binary.BigEndian, &n); err != nil {
			return 0, nil, err
		}
		length = uint64(n)
	case 127:
		if err := binary.Read(r, binary.BigEndian, &length); err != nil {
			return 0, nil, err
		}
	}
	if length > 64<<10 {
		return 0, nil, fmt.Errorf("frame too large: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

func writeFrame(w *bufio.Writer, opcode byte, payload []byte) error {
	if err := w.WriteByte(0x80 | opcode); err != nil {
		return err
	}
	switch {
	case len(payload) < 126:
		if err := w.WriteByte(byte(len(payload))); err != nil {
			return err
		}
	case len(payload) <= 0xffff:
		if err := w.WriteByte(126); err != nil {
			return err
		}
		if err := binary.Write(w, binary.BigEndian, uint16(len(payload))); err != nil {
			return err
		}
	default:
		if err := w.WriteByte(127); err != nil {
			return err
		}
		if err := binary.Write(w, binary.BigEndian, uint64(len(payload))); err != nil {
			return err
		}
	}
	_, err := w.Write(payload)
	return err
}
