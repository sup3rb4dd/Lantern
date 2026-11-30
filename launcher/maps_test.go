package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// writeTestPMTiles writes a PMTiles v3 archive holding the given tiles, with a gzip
// root directory and, when leafSize > 0, leaf directories of that many entries.
func writeTestPMTiles(t *testing.T, path string, tiles map[[3]uint32][]byte, leafSize int) {
	t.Helper()
	type tile struct {
		id   uint64
		data []byte
	}
	var ts []tile
	minZ, maxZ := uint8(255), uint8(0)
	for k, v := range tiles {
		z := uint8(k[0])
		ts = append(ts, tile{zxyToTileID(z, k[1], k[2]), v})
		minZ, maxZ = min(minZ, z), max(maxZ, z)
	}
	sort.Slice(ts, func(a, b int) bool { return ts[a].id < ts[b].id })
	var data bytes.Buffer
	var entries []pmEntry
	for _, tl := range ts {
		entries = append(entries, pmEntry{TileID: tl.id, Offset: uint64(data.Len()), Length: uint32(len(tl.data)), RunLength: 1})
		data.Write(tl.data)
	}
	ser := func(es []pmEntry) []byte {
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
		var z bytes.Buffer
		zw := gzip.NewWriter(&z)
		zw.Write(b)
		zw.Close()
		return z.Bytes()
	}
	var root, leaves []byte
	if leafSize > 0 {
		var rootEs []pmEntry
		for i := 0; i < len(entries); i += leafSize {
			chunk := entries[i:min(i+leafSize, len(entries))]
			l := ser(chunk)
			rootEs = append(rootEs, pmEntry{TileID: chunk[0].TileID, Offset: uint64(len(leaves)), Length: uint32(len(l))})
			leaves = append(leaves, l...)
		}
		root = ser(rootEs)
	} else {
		root = ser(entries)
	}
	h := make([]byte, 127)
	copy(h, "PMTiles")
	h[7] = 3
	put := func(o int, v uint64) { binary.LittleEndian.PutUint64(h[o:], v) }
	rootOff := uint64(127)
	metaOff := rootOff + uint64(len(root))
	leafOff := metaOff + 2
	dataOff := leafOff + uint64(len(leaves))
	put(8, rootOff)
	put(16, uint64(len(root)))
	put(24, metaOff)
	put(32, 2)
	put(40, leafOff)
	put(48, uint64(len(leaves)))
	put(56, dataOff)
	put(64, uint64(data.Len()))
	put(72, uint64(len(ts)))
	put(80, uint64(len(ts)))
	put(88, uint64(len(ts)))
	h[96] = 1 // clustered
	h[97] = 2 // gzip directories
	h[98] = 1 // tiles not compressed
	h[99] = 4 // webp
	h[100], h[101] = minZ, maxZ
	deg := func(o int, v float64) { binary.LittleEndian.PutUint32(h[o:], uint32(int32(v*1e7))) }
	deg(102, -180)
	deg(106, -85)
	deg(110, 180)
	deg(114, 85)
	var out bytes.Buffer
	out.Write(h)
	out.Write(root)
	out.WriteString("{}")
	out.Write(leaves)
	out.Write(data.Bytes())
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTileIDs(t *testing.T) {
	// Values from the PMTiles spec.
	cases := []struct {
		z    uint8
		x, y uint32
		id   uint64
	}{{0, 0, 0, 0}, {1, 0, 0, 1}, {1, 0, 1, 2}, {1, 1, 1, 3}, {1, 1, 0, 4}, {2, 0, 0, 5}, {3, 7, 0, 84}, {12, 3423, 1763, 19078479}}
	for _, c := range cases {
		if got := zxyToTileID(c.z, c.x, c.y); got != c.id {
			t.Errorf("zxyToTileID(%d,%d,%d) = %d, want %d", c.z, c.x, c.y, got, c.id)
		}
	}
}

func allTiles(maxz uint32) map[[3]uint32][]byte {
	tiles := map[[3]uint32][]byte{}
	for z := uint32(0); z <= maxz; z++ {
		for x := uint32(0); x < 1<<z; x++ {
			for y := uint32(0); y < 1<<z; y++ {
				if (x+y+z)%5 == 3 { // leave gaps, like ocean in a real map
					continue
				}
				tiles[[3]uint32{z, x, y}] = []byte(fmt.Sprintf("tile %d/%d/%d", z, x, y))
			}
		}
	}
	return tiles
}

func TestPMTilesReader(t *testing.T) {
	tiles := allTiles(5)
	for _, leaf := range []int{0, 7} {
		path := filepath.Join(t.TempDir(), "t.pmtiles")
		writeTestPMTiles(t, path, tiles, leaf)
		if out := os.Getenv("LANTERN_KEEP_PMTILES"); out != "" && leaf > 0 {
			b, _ := os.ReadFile(path)
			os.WriteFile(out, b, 0o644)
		}
		r, err := openPMTiles(path)
		if err != nil {
			t.Fatal(err)
		}
		for z := uint32(0); z <= 6; z++ {
			for x := uint32(0); x < 1<<z; x++ {
				for y := uint32(0); y < 1<<z; y++ {
					got, err := r.Tile(uint8(z), x, y)
					if err != nil {
						t.Fatal(err)
					}
					want := tiles[[3]uint32{z, x, y}]
					if !bytes.Equal(got, want) {
						t.Fatalf("leaf=%d tile %d/%d/%d = %q, want %q", leaf, z, x, y, got, want)
					}
				}
			}
		}
		r.Close()
	}
}

func TestTerrainHandler(t *testing.T) {
	dir := t.TempDir()
	writeTestPMTiles(t, filepath.Join(dir, "a.pmtiles"), map[[3]uint32][]byte{{1, 0, 0}: []byte("A")}, 0)
	writeTestPMTiles(t, filepath.Join(dir, "b.pmtiles"), map[[3]uint32][]byte{{1, 1, 1}: []byte("B")}, 0)
	tt := &terrainTiles{readers: map[string]*terrainFile{}}
	h := tt.handler(dir)
	get := func(p string) (int, string, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		return rec.Code, rec.Body.String(), rec.Header().Get("Content-Type")
	}
	if c, b, ct := get("/terrain-tiles/1/0/0"); c != 200 || b != "A" || ct != "image/webp" {
		t.Errorf("1/0/0: %d %q %q", c, b, ct)
	}
	if c, b, _ := get("/terrain-tiles/1/1/1.webp"); c != 200 || b != "B" {
		t.Errorf("1/1/1: %d %q", c, b)
	}
	for _, p := range []string{"/terrain-tiles/1/0/1", "/terrain-tiles/1/2/0", "/terrain-tiles/x", "/terrain-tiles/99/0/0"} {
		if c, _, _ := get(p); c != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", p, c)
		}
	}
	// Deleting a file drops it.
	tt.forget(filepath.Join(dir, "a.pmtiles"))
	os.Remove(filepath.Join(dir, "a.pmtiles"))
	if c, _, _ := get("/terrain-tiles/1/0/0"); c != http.StatusNotFound {
		t.Errorf("deleted file still served: %d", c)
	}
	if info := terrainInfo(t.TempDir()); info["maxzoom"] != 0 {
		t.Errorf("empty terrain info: %v", info)
	}
}

func TestPrepareMapJob(t *testing.T) {
	ok := Job{Kind: "map", Title: "Oklahoma + Texas", Rects: []MapRect{{-103.03, 33.6, -94.4, 37.03}}, MaxZoom: 12, Terrain: true}
	if err := prepareMapJob(&ok); err != nil {
		t.Fatal(err)
	}
	if ok.File != "oklahoma-texas.pmtiles" || ok.MaxZoom != 12 {
		t.Errorf("got file %q zoom %d", ok.File, ok.MaxZoom)
	}
	bad := []Job{
		{Title: "x"},
		{Title: "x", Rects: []MapRect{{10, 0, 5, 1}}},
		{Title: "x", Rects: []MapRect{{-200, 0, 5, 1}}},
		{Title: "x", Rects: []MapRect{{0, 0, 5, 89}}},
	}
	for i, j := range bad {
		if err := prepareMapJob(&j); err == nil {
			t.Errorf("bad job %d accepted", i)
		}
	}
	j := Job{Rects: []MapRect{{0, 0, 1, 1}}, MaxZoom: 99, Title: "../../Windows/évil"}
	prepareMapJob(&j)
	if j.MaxZoom != 15 || j.File != "windows-vil.pmtiles" {
		t.Errorf("got zoom %d file %q", j.MaxZoom, j.File)
	}
	if terrainZoom(15) != 12 || terrainZoom(9) != 9 {
		t.Error("terrainZoom")
	}
}

func TestRegionGeoJSON(t *testing.T) {
	var g struct {
		Type     string
		Geometry struct {
			Type        string
			Coordinates [][][][2]float64
		}
	}
	if err := json.Unmarshal(regionGeoJSON([]MapRect{{1, 2, 3, 4}, {-180, 50, -170, 60}}), &g); err != nil {
		t.Fatal(err)
	}
	if g.Type != "Feature" || g.Geometry.Type != "MultiPolygon" || len(g.Geometry.Coordinates) != 2 {
		t.Fatalf("%+v", g)
	}
	ring := g.Geometry.Coordinates[0][0]
	if len(ring) != 5 || ring[0] != ring[4] || ring[2] != [2]float64{3, 4} {
		t.Errorf("ring %v", ring)
	}
}
