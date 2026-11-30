package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

func TestWritePMTiles(t *testing.T) {
	// Many tiles (to force leaf directories), with repeats to check de-duplication.
	var tiles []tileRef
	var data bytes.Buffer
	want := map[uint64][]byte{}
	for z := uint8(0); z <= 8; z++ {
		for x := uint32(0); x < 1<<z; x++ {
			for y := uint32(0); y < 1<<z; y++ {
				id := zxyToTileID(z, x, y)
				var b []byte
				switch {
				case (x*7+y)%11 == 0: // no tile here
				case z >= 7 && x%3 == 0:
					b = []byte("same blank paper tile")
				default:
					b = []byte(fmt.Sprintf("jpeg %d/%d/%d", z, x, y))
				}
				tiles = append(tiles, tileRef{id: id, z: z, x: x, y: y, off: uint64(data.Len()), n: uint32(len(b)), fetched: true})
				data.Write(b)
				if b != nil {
					want[id] = b
				}
			}
		}
	}
	path := filepath.Join(t.TempDir(), "usgs.pmtiles")
	src := bytes.NewReader(data.Bytes())
	if err := writePMTiles(path, tiles, src, 3, MapRect{-100, 30, -90, 40}, map[string]any{"name": "test"}); err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("LANTERN_KEEP_WRITTEN"); out != "" {
		b, _ := os.ReadFile(path)
		os.WriteFile(out, b, 0o644)
	}
	r, err := openPMTiles(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.h.LeafLength == 0 {
		t.Error("expected leaf directories for this many tiles")
	}
	if r.h.MinZoom != 1 || r.h.MaxZoom != 8 || r.h.TileType != 3 || r.h.MinLon != -100 || r.h.MaxLat != 40 {
		t.Errorf("header %+v", r.h)
	}
	for _, tl := range tiles {
		got, err := r.Tile(tl.z, tl.x, tl.y)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want[tl.id]) {
			t.Fatalf("tile %d/%d/%d = %q, want %q", tl.z, tl.x, tl.y, got, want[tl.id])
		}
	}
	st, _ := os.Stat(path)
	if st.Size() > int64(data.Len())+400_000 {
		t.Errorf("file is %d bytes; duplicates weren't shared", st.Size())
	}
	if err := writePMTiles(path, nil, src, 3, MapRect{0, 0, 1, 1}, nil); err != errNoTiles {
		t.Errorf("empty map: %v", err)
	}
}

func TestTilesFor(t *testing.T) {
	// Oklahoma at zoom 12, plus a box overlapping it: overlapping tiles counted once.
	ok := MapRect{-103.03, 33.62, -94.41, 37.03}
	a, err := tilesFor([]MapRect{ok}, 12, usgsMaxTiles)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := tilesFor([]MapRect{ok, {-98, 35, -97, 36}}, 12, usgsMaxTiles)
	if len(a) != len(b) || len(a) < 5000 || len(a) > 8000 {
		t.Errorf("tiles: %d and %d", len(a), len(b))
	}
	for i := 1; i < len(a); i++ {
		if a[i].id <= a[i-1].id {
			t.Fatal("tiles not in PMTiles order")
		}
	}
	if a[0].z != 0 || a[len(a)-1].z != 12 {
		t.Error("zoom range")
	}
	if _, err := tilesFor([]MapRect{{-125, 24, -66, 49.5}}, 16, usgsMaxTiles); err != errTooManyTiles {
		t.Errorf("whole US at zoom 16 should be refused: %v", err)
	}
	if r := usgsRects([]MapRect{{-110, 20, -100, 30}, {10, 40, 20, 50}}); len(r) != 1 || r[0] != (MapRect{-110, 24.4, -100, 30}) {
		t.Errorf("usgsRects: %v", r)
	}
	if n, _, _ := EstimateUSGS([]MapRect{{10, 40, 20, 50}}, 15); n != 0 {
		t.Errorf("Europe should need no USGS tiles, got %d", n)
	}
	if usgsZoom(15) != 16 || usgsZoom(12) != 15 || usgsZoom(9) != 12 {
		t.Error("usgsZoom")
	}
	if commas(1234567) != "1,234,567" || commas(12) != "12" {
		t.Error("commas")
	}
}

// A fake USGS server: some tiles missing, some requests fail once, to check retries and resume.
func TestDownloadUSGS(t *testing.T) {
	var calls, fails int64
	failOnce := sync.Map{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&calls, 1)
		var z, y, x int
		fmt.Sscanf(r.URL.Path, "/tile/%d/%d/%d", &z, &y, &x)
		if (x+y)%13 == 5 {
			http.NotFound(w, r)
			return
		}
		if (x*3+y)%17 == 2 {
			if _, again := failOnce.LoadOrStore(r.URL.Path, true); !again {
				atomic.AddInt64(&fails, 1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.Write(append([]byte{0xFF, 0xD8, 0xFF}, []byte(fmt.Sprintf("%d/%d/%d", z, x, y))...))
	}))
	defer srv.Close()
	old := usgsTopoTiles
	usgsTopoTiles = srv.URL + "/tile/{z}/{y}/{x}"
	defer func() { usgsTopoTiles = old }()

	root := t.TempDir()
	p := newPaths(root)
	os.MkdirAll(p.Temp, 0o755)
	d := &Downloader{p: p, client: srv.Client()}
	j := &Job{Kind: "map", Title: "Test area", Rects: []MapRect{{-97.6, 35.4, -97.4, 35.6}}, MaxZoom: 9, Topo: true}
	if err := prepareMapJob(j); err != nil {
		t.Fatal(err)
	}
	// Stop it partway, then resume.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for atomic.LoadInt64(&calls) < 8 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	if err := d.downloadUSGS(ctx, j, 0, 0); err == nil {
		t.Fatal("expected the first run to be stopped")
	}
	before := atomic.LoadInt64(&calls)
	if err := d.downloadUSGS(context.Background(), j, 0, 0); err != nil {
		t.Fatal(err)
	}
	tiles, _ := tilesFor(j.Rects, usgsZoom(9), usgsMaxTiles)
	if after := atomic.LoadInt64(&calls) - before; after >= int64(len(tiles)) {
		t.Errorf("resume refetched everything: %d calls after resume for %d tiles", after, len(tiles))
	}
	r, err := openPMTiles(filepath.Join(p.Maps, "usgs-topo", "test-area.pmtiles"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, tl := range tiles {
		got, _ := r.Tile(tl.z, tl.x, tl.y)
		if (tl.x+tl.y)%13 == 5 {
			if got != nil {
				t.Errorf("%d/%d/%d should be missing", tl.z, tl.x, tl.y)
			}
			continue
		}
		if want := fmt.Sprintf("%d/%d/%d", tl.z, tl.x, tl.y); !bytes.HasSuffix(got, []byte(want)) {
			t.Errorf("%d/%d/%d = %q", tl.z, tl.x, tl.y, got)
		}
	}
	if fileExists(filepath.Join(p.Temp, "usgs-test-area.index")) {
		t.Error("work files left behind")
	}
	if atomic.LoadInt64(&fails) == 0 {
		t.Error("the test server never failed a request; retries weren't exercised")
	}
}

func TestPrepareMapJob(t *testing.T) {
	ok := Job{Kind: "map", Title: "Oklahoma + Texas", Rects: []MapRect{{-103.03, 33.6, -94.4, 37.03}}, MaxZoom: 12, Topo: true}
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
