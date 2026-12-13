package coord

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// modelShape is what the coordinator reads from a model file's header to
// size its context memory.
type modelShape struct {
	// KVBytesPerToken is the engine's key/value cache per token of context,
	// at 16-bit precision (the engine's default): 2 bytes x layers x
	// key/value heads x (key length + value length).
	KVBytesPerToken int64
	// TrainedContext is the longest context the model was trained for; 0
	// when the file does not say.
	TrainedContext int
}

const ggufMagic = 0x46554747 // "GGUF", little-endian

// GGUF value types.
const (
	gU8, gI8, gU16, gI16, gU32, gI32, gF32, gBool, gString, gArray, gU64, gI64, gF64 = 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12
)

var errNotGGUF = errors.New("not a GGUF model file")

// readShape reads the metadata at the start of a GGUF file (the format
// llama.cpp's engine loads). Only the header is read, never the weights;
// large arrays (the tokenizer's vocabulary) are skipped.
func readShape(path string) (modelShape, error) {
	f, err := os.Open(path)
	if err != nil {
		return modelShape{}, err
	}
	defer f.Close()
	return parseShape(bufio.NewReaderSize(f, 1<<16))
}

func parseShape(r io.Reader) (modelShape, error) {
	g := &ggufReader{r: r}
	if g.u32() != ggufMagic {
		return modelShape{}, errNotGGUF
	}
	if v := g.u32(); v < 2 || v > 3 {
		return modelShape{}, fmt.Errorf("GGUF version %d is not supported", v)
	}
	g.u64() // tensor count
	nkv := g.u64()
	if g.err != nil || nkv > 1<<16 {
		return modelShape{}, errNotGGUF
	}
	strs := map[string]string{}
	nums := map[string]int64{}
	for range nkv {
		key := g.str(1 << 10)
		typ := g.u32()
		if typ == gString {
			strs[key] = g.str(1 << 20)
		} else if n, ok := g.value(typ); ok {
			nums[key] = n
		}
		if g.err != nil {
			return modelShape{}, fmt.Errorf("reading model metadata: %w", g.err)
		}
	}
	arch := strs["general.architecture"]
	if arch == "" {
		return modelShape{}, errors.New("model file names no architecture")
	}
	layers := nums[arch+".block_count"]
	embed := nums[arch+".embedding_length"]
	heads := nums[arch+".attention.head_count"]
	kvHeads := nums[arch+".attention.head_count_kv"]
	if kvHeads == 0 {
		kvHeads = heads
	}
	kLen, vLen := nums[arch+".attention.key_length"], nums[arch+".attention.value_length"]
	if heads > 0 {
		if kLen == 0 {
			kLen = embed / heads
		}
		if vLen == 0 {
			vLen = embed / heads
		}
	}
	if layers <= 0 || kvHeads <= 0 || kLen+vLen <= 0 {
		return modelShape{}, fmt.Errorf("model file lacks the %s attention shape", arch)
	}
	return modelShape{KVBytesPerToken: 2 * layers * kvHeads * (kLen + vLen), TrainedContext: int(nums[arch+".context_length"])}, nil
}

type ggufReader struct {
	r   io.Reader
	err error
	buf [8]byte
}

func (g *ggufReader) read(n int) []byte {
	if g.err != nil {
		return g.buf[:n]
	}
	_, g.err = io.ReadFull(g.r, g.buf[:n])
	return g.buf[:n]
}

func (g *ggufReader) u32() uint32 { return binary.LittleEndian.Uint32(g.read(4)) }
func (g *ggufReader) u64() uint64 { return binary.LittleEndian.Uint64(g.read(8)) }

func (g *ggufReader) str(limit uint64) string {
	n := g.u64()
	if g.err != nil {
		return ""
	}
	if n > limit {
		g.err = fmt.Errorf("metadata string of %d bytes", n)
		return ""
	}
	b := make([]byte, n)
	_, g.err = io.ReadFull(g.r, b)
	return string(b)
}

// value reads one value of type typ; integers come back as numbers, and an
// integer array as its largest element (per-layer head counts).
func (g *ggufReader) value(typ uint32) (int64, bool) {
	switch typ {
	case gU8, gI8, gBool:
		b := g.read(1)
		if typ == gI8 {
			return int64(int8(b[0])), true
		}
		return int64(b[0]), typ != gBool
	case gU16:
		return int64(binary.LittleEndian.Uint16(g.read(2))), true
	case gI16:
		return int64(int16(binary.LittleEndian.Uint16(g.read(2)))), true
	case gU32:
		return int64(g.u32()), true
	case gI32:
		return int64(int32(g.u32())), true
	case gF32:
		g.read(4)
		return 0, false
	case gU64:
		return int64(g.u64()), true
	case gI64:
		return int64(g.u64()), true
	case gF64:
		g.read(8)
		return 0, false
	case gString:
		g.str(1 << 20)
		return 0, false
	case gArray:
		et := g.u32()
		n := g.u64()
		if n > 1<<24 || et == gArray {
			g.err = fmt.Errorf("metadata array of %d items", n)
			return 0, false
		}
		var best int64
		ints := true
		for range n {
			v, ok := g.value(et)
			if g.err != nil {
				return 0, false
			}
			ints = ints && ok
			best = max(best, v)
		}
		return best, ints && n > 0
	}
	g.err = fmt.Errorf("metadata value of unknown type %d", typ)
	return 0, false
}
