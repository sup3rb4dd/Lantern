package main

// A small PMTiles v3 (https://github.com/protomaps/PMTiles) writer, used to
// pack downloaded USGS Topo tiles into one map file, and a reader used to
// check those files.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
)

type pmHeader struct {
	RootOffset, RootLength         uint64
	LeafOffset, LeafLength         uint64
	DataOffset, DataLength         uint64
	InternalCompression            byte
	TileCompression, TileType      byte
	MinZoom, MaxZoom               byte
	MinLon, MinLat, MaxLon, MaxLat float64
}

type pmEntry struct {
	TileID    uint64
	Offset    uint64
	Length    uint32
	RunLength uint32
}

type pmReader struct {
	f      *os.File
	h      pmHeader
	root   []pmEntry
	mu     sync.Mutex
	leaves map[uint64][]pmEntry // leaf directories by offset (small cache)
}

func openPMTiles(path string) (*pmReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 127)
	if _, err := io.ReadFull(f, buf); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: too short to be a map file", path)
	}
	if string(buf[:7]) != "PMTiles" || buf[7] != 3 {
		f.Close()
		return nil, fmt.Errorf("%s: not a PMTiles v3 file", path)
	}
	u := func(o int) uint64 { return binary.LittleEndian.Uint64(buf[o:]) }
	deg := func(o int) float64 { return float64(int32(binary.LittleEndian.Uint32(buf[o:]))) / 1e7 }
	r := &pmReader{f: f, leaves: map[uint64][]pmEntry{}}
	r.h = pmHeader{
		RootOffset: u(8), RootLength: u(16), LeafOffset: u(40), LeafLength: u(48),
		DataOffset: u(56), DataLength: u(64),
		InternalCompression: buf[97], TileCompression: buf[98], TileType: buf[99],
		MinZoom: buf[100], MaxZoom: buf[101],
		MinLon: deg(102), MinLat: deg(106), MaxLon: deg(110), MaxLat: deg(114),
	}
	r.root, err = r.readDir(r.h.RootOffset, r.h.RootLength)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

func (r *pmReader) Close() error { return r.f.Close() }

func (r *pmReader) readAt(off, n uint64) ([]byte, error) {
	if n > 64<<20 {
		return nil, errors.New("map file section too large")
	}
	b := make([]byte, n)
	_, err := r.f.ReadAt(b, int64(off))
	return b, err
}

func decompress(b []byte, c byte) ([]byte, error) {
	switch c {
	case 0, 1: // unknown, none
		return b, nil
	case 2:
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return io.ReadAll(io.LimitReader(zr, 256<<20))
	default:
		return nil, fmt.Errorf("map file uses a compression Lantern can't read (%d)", c)
	}
}

func (r *pmReader) readDir(off, n uint64) ([]pmEntry, error) {
	raw, err := r.readAt(off, n)
	if err != nil {
		return nil, err
	}
	b, err := decompress(raw, r.h.InternalCompression)
	if err != nil {
		return nil, err
	}
	return parseDirectory(b)
}

func parseDirectory(b []byte) ([]pmEntry, error) {
	rd := bytes.NewReader(b)
	next := func() (uint64, error) { return binary.ReadUvarint(rd) }
	n, err := next()
	if err != nil || n > 10_000_000 {
		return nil, errors.New("bad map directory")
	}
	es := make([]pmEntry, n)
	var id uint64
	for i := range es {
		v, err := next()
		if err != nil {
			return nil, errors.New("bad map directory")
		}
		id += v
		es[i].TileID = id
	}
	for i := range es {
		v, err := next()
		if err != nil {
			return nil, errors.New("bad map directory")
		}
		es[i].RunLength = uint32(v)
	}
	for i := range es {
		v, err := next()
		if err != nil {
			return nil, errors.New("bad map directory")
		}
		es[i].Length = uint32(v)
	}
	for i := range es {
		v, err := next()
		if err != nil {
			return nil, errors.New("bad map directory")
		}
		if v == 0 && i > 0 {
			es[i].Offset = es[i-1].Offset + uint64(es[i-1].Length)
		} else {
			es[i].Offset = v - 1
		}
	}
	return es, nil
}

// findEntry returns the last entry whose TileID <= id.
func findEntry(es []pmEntry, id uint64) (pmEntry, bool) {
	i := sort.Search(len(es), func(i int) bool { return es[i].TileID > id }) - 1
	if i < 0 {
		return pmEntry{}, false
	}
	return es[i], true
}

// Tile returns the raw (still tile-compressed) bytes for z/x/y, or nil if the archive doesn't have it.
func (r *pmReader) Tile(z uint8, x, y uint32) ([]byte, error) {
	if z < r.h.MinZoom || z > r.h.MaxZoom {
		return nil, nil
	}
	id := zxyToTileID(z, x, y)
	dir := r.root
	for depth := 0; depth < 4; depth++ {
		e, ok := findEntry(dir, id)
		if !ok {
			return nil, nil
		}
		if e.RunLength == 0 { // leaf directory
			r.mu.Lock()
			leaf, cached := r.leaves[e.Offset]
			r.mu.Unlock()
			if !cached {
				var err error
				leaf, err = r.readDir(r.h.LeafOffset+e.Offset, uint64(e.Length))
				if err != nil {
					return nil, err
				}
				r.mu.Lock()
				if len(r.leaves) > 64 {
					r.leaves = map[uint64][]pmEntry{}
				}
				r.leaves[e.Offset] = leaf
				r.mu.Unlock()
			}
			dir = leaf
			continue
		}
		if id-e.TileID >= uint64(e.RunLength) {
			return nil, nil
		}
		return r.readAt(r.h.DataOffset+e.Offset, uint64(e.Length))
	}
	return nil, errors.New("map directories nested too deep")
}

// zxyToTileID numbers tiles along a Hilbert curve, level by level, as PMTiles does.
func zxyToTileID(z uint8, x, y uint32) uint64 {
	var acc uint64
	for i := uint8(0); i < z; i++ {
		acc += uint64(1) << (2 * i)
	}
	n := uint64(1) << z
	tx, ty := uint64(x), uint64(y)
	var d uint64
	for s := n / 2; s > 0; s /= 2 {
		var rx, ry uint64
		if tx&s > 0 {
			rx = 1
		}
		if ty&s > 0 {
			ry = 1
		}
		d += s * s * ((3 * rx) ^ ry)
		if ry == 0 {
			if rx == 1 {
				tx = n - 1 - tx
				ty = n - 1 - ty
			}
			tx, ty = ty, tx
		}
	}
	return acc + d
}

func pmContentType(t byte) string {
	switch t {
	case 1:
		return "application/x-protobuf"
	case 2:
		return "image/png"
	case 3:
		return "image/jpeg"
	case 4:
		return "image/webp"
	case 5:
		return "image/avif"
	}
	return "application/octet-stream"
}

// ---------- writer ----------

func serializeDirectory(es []pmEntry) []byte {
	var b []byte
	b = binary.AppendUvarint(b, uint64(len(es)))
	var last uint64
	for _, e := range es {
		b = binary.AppendUvarint(b, e.TileID-last)
		last = e.TileID
	}
	for _, e := range es {
		b = binary.AppendUvarint(b, uint64(e.RunLength))
	}
	for _, e := range es {
		b = binary.AppendUvarint(b, uint64(e.Length))
	}
	for i, e := range es {
		if i > 0 && e.Offset == es[i-1].Offset+uint64(es[i-1].Length) {
			b = binary.AppendUvarint(b, 0)
		} else {
			b = binary.AppendUvarint(b, e.Offset+1)
		}
	}
	return gzipBytes(b)
}

func gzipBytes(b []byte) []byte {
	var z bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&z, gzip.BestCompression)
	zw.Write(b)
	zw.Close()
	return z.Bytes()
}

// buildDirectories makes a root directory that fits in the first 16 KB of the
// file, with leaf directories when there are too many tiles for the root alone.
func buildDirectories(es []pmEntry) (root, leaves []byte) {
	const rootMax = 16384 - 127
	if root = serializeDirectory(es); len(root) <= rootMax {
		return root, nil
	}
	for leafSize := 4096; ; leafSize *= 2 {
		var rootEs []pmEntry
		leaves = leaves[:0]
		for i := 0; i < len(es); i += leafSize {
			chunk := es[i:min(i+leafSize, len(es))]
			l := serializeDirectory(chunk)
			rootEs = append(rootEs, pmEntry{TileID: chunk[0].TileID, Offset: uint64(len(leaves)), Length: uint32(len(l))})
			leaves = append(leaves, l...)
		}
		if root = serializeDirectory(rootEs); len(root) <= rootMax {
			return root, leaves
		}
	}
}

// writePMTiles writes the fetched tiles (bytes in src at each tile's off/n) as a
// PMTiles archive. Identical tiles, like empty paper or open water, are stored once.
func writePMTiles(path string, tiles []tileRef, src io.ReaderAt, tileType byte, bounds MapRect, meta map[string]any) error {
	sorted := make([]tileRef, 0, len(tiles))
	for _, t := range tiles {
		if t.fetched && t.n > 0 {
			sorted = append(sorted, t)
		}
	}
	if len(sorted) == 0 {
		return errNoTiles
	}
	sort.Slice(sorted, func(a, b int) bool { return sorted[a].id < sorted[b].id })

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// Header and root directory go in the first 16 KB, written last.
	if _, err := f.Seek(16384, io.SeekStart); err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	dataStart := uint64(16384)
	var dataLen uint64
	seen := map[[32]byte]uint64{}
	var es []pmEntry
	var contents uint64
	buf := make([]byte, 0, 64<<10)
	minZ, maxZ := uint8(255), uint8(0)
	for _, t := range sorted {
		if cap(buf) < int(t.n) {
			buf = make([]byte, t.n)
		}
		b := buf[:t.n]
		if _, err := src.ReadAt(b, int64(t.off)); err != nil {
			return fmt.Errorf("reading downloaded tiles: %w", err)
		}
		minZ, maxZ = min(minZ, t.z), max(maxZ, t.z)
		h := sha256.Sum256(b)
		off, dup := seen[h]
		if !dup {
			off = dataLen
			seen[h] = off
			if _, err := w.Write(b); err != nil {
				return err
			}
			dataLen += uint64(len(b))
			contents++
		}
		if n := len(es); n > 0 && es[n-1].Offset == off && es[n-1].TileID+uint64(es[n-1].RunLength) == t.id {
			es[n-1].RunLength++
			continue
		}
		es = append(es, pmEntry{TileID: t.id, Offset: off, Length: t.n, RunLength: 1})
	}
	root, leaves := buildDirectories(es)
	metaJSON, _ := json.Marshal(meta)
	metaGz := gzipBytes(metaJSON)
	metaOff := dataStart + dataLen
	leafOff := metaOff + uint64(len(metaGz))
	if _, err := w.Write(metaGz); err != nil {
		return err
	}
	if _, err := w.Write(leaves); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}

	h := make([]byte, 127)
	copy(h, "PMTiles")
	h[7] = 3
	put := func(o int, v uint64) { binary.LittleEndian.PutUint64(h[o:], v) }
	put(8, 127)
	put(16, uint64(len(root)))
	put(24, metaOff)
	put(32, uint64(len(metaGz)))
	put(40, leafOff)
	put(48, uint64(len(leaves)))
	put(56, dataStart)
	put(64, dataLen)
	put(72, uint64(len(sorted)))
	put(80, uint64(len(es)))
	put(88, contents)
	h[96] = 1 // clustered
	h[97] = 2 // gzip directories
	h[98] = 1 // tiles stored as-is
	h[99] = tileType
	h[100], h[101] = minZ, maxZ
	deg := func(o int, v float64) { binary.LittleEndian.PutUint32(h[o:], uint32(int32(v*1e7))) }
	deg(102, bounds[0])
	deg(106, bounds[1])
	deg(110, bounds[2])
	deg(114, bounds[3])
	h[118] = minZ
	deg(119, (bounds[0]+bounds[2])/2)
	deg(123, (bounds[1]+bounds[3])/2)
	if _, err := f.WriteAt(append(h, root...), 0); err != nil {
		return err
	}
	return f.Sync()
}
