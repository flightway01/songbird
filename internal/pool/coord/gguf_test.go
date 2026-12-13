package coord

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/store"
)

// ggufFile builds a GGUF header with the given metadata.
func ggufFile(kv [][2]any) []byte {
	var b bytes.Buffer
	w := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { w(uint64(len(s))); b.WriteString(s) }
	w(uint32(ggufMagic))
	w(uint32(3))
	w(uint64(0))
	w(uint64(len(kv)))
	for _, p := range kv {
		str(p[0].(string))
		switch v := p[1].(type) {
		case string:
			w(uint32(gString))
			str(v)
		case uint32:
			w(uint32(gU32))
			w(v)
		case float32:
			w(uint32(gF32))
			w(v)
		case []string:
			w(uint32(gArray))
			w(uint32(gString))
			w(uint64(len(v)))
			for _, s := range v {
				str(s)
			}
		case []int32:
			w(uint32(gArray))
			w(uint32(gI32))
			w(uint64(len(v)))
			for _, x := range v {
				w(x)
			}
		}
	}
	b.WriteString("weights follow")
	return b.Bytes()
}

// A 3B-class shape: 28 layers, 24 heads, 8 key/value heads, 3072 wide.
var smallShape = [][2]any{
	{"general.architecture", "llama"},
	{"general.name", "test"},
	{"tokenizer.ggml.tokens", strings.Fields(strings.Repeat("a b c ", 1000))},
	{"llama.block_count", uint32(28)},
	{"llama.context_length", uint32(131072)},
	{"llama.embedding_length", uint32(3072)},
	{"llama.attention.head_count", uint32(24)},
	{"llama.attention.head_count_kv", uint32(8)},
	{"llama.rope.freq_base", float32(500000)},
}

func TestReadShapeFromTheHeader(t *testing.T) {
	sh, err := parseShape(bytes.NewReader(ggufFile(smallShape)))
	if err != nil {
		t.Fatal(err)
	}
	// 2 bytes x 28 layers x 8 heads x (128 + 128): 112 KiB a token.
	if sh.KVBytesPerToken != 2*28*8*256 || sh.TrainedContext != 131072 {
		t.Fatalf("shape = %+v", sh)
	}
	// Per-layer head counts (an array) count by their largest.
	perLayer := append([][2]any{}, smallShape...)
	perLayer[7] = [2]any{"llama.attention.head_count_kv", []int32{4, 8, 2}}
	if sh, err := parseShape(bytes.NewReader(ggufFile(perLayer))); err != nil || sh.KVBytesPerToken != 2*28*8*256 {
		t.Fatalf("per-layer heads: %+v %v", sh, err)
	}
	for name, data := range map[string][]byte{
		"not gguf":        []byte("random bytes, not a model"),
		"no architecture": ggufFile(smallShape[1:]),
		"truncated":       ggufFile(smallShape)[:200],
	} {
		if _, err := parseShape(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: read a shape", name)
		}
	}
}

// Placement counts the context memory: file x safety factor, plus the
// key/value cache for context x slots.
func TestNeedCountsContextMemory(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "m.gguf")
	os.WriteFile(p, ggufFile(smallShape), 0o600)
	sh, err := readShape(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultPool()
	cfg.SafetyFactor = 1
	cfg.Models = []config.PoolModel{{Name: "m1", Context: 4096}, {Name: "big", Context: 1 << 20}}
	c := &Coordinator{cfg: cfg, shapes: map[string]modelShape{"aa": sh}}
	m := &machine{status: wire.Status{Slots: 4}}
	md := store.Model{Name: "m1", SHA256: "aa", Size: 1000}
	if got, want := c.need(md, m), int64(1000+114688*4096*4); got != want {
		t.Errorf("need = %d, want %d", got, want)
	}
	// A context beyond what the model was trained for is cut to it.
	if got := c.contextFor(store.Model{Name: "big", SHA256: "aa"}); got != 131072 {
		t.Errorf("context = %d, want the trained 131072", got)
	}
	// An unreadable header counts the file only.
	if got := c.need(store.Model{Name: "m1", SHA256: "bb", Size: 1000}, m); got != 1000 {
		t.Errorf("need without a shape = %d", got)
	}
}
