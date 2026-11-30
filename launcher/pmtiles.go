package main

// A small reader for PMTiles v3 archives (https://github.com/protomaps/PMTiles),
// so Lantern can serve terrain tiles to the map's contour-line generator as
// plain /z/x/y URLs.

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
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
