package main

// USGS Topo: the official topographic map from the U.S. Geological Survey's
// The National Map (contours, trails, summits and other named landforms,
// water, boundaries, shaded relief). It is public domain. Lantern downloads
// its map tiles for the picked areas and packs them into one .pmtiles file in
// lantern\maps\usgs-topo, named like the street map it goes with.
// Service: https://basemap.nationalmap.gov/arcgis/rest/services/USGSTopo/MapServer

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var usgsTopoTiles = envOr("LANTERN_USGS_TOPO", "https://basemap.nationalmap.gov/arcgis/rest/services/USGSTopo/MapServer/tile/{z}/{y}/{x}")

const (
	usgsMaxZoom      = 16 // the service is cached to 1:9,028 (zoom 16)
	usgsWorkers      = 6  // be gentle with USGS's servers
	usgsMaxTiles     = 3_000_000
	usgsAvgTileBytes = 15_000 // for size estimates before downloading
)

// usgsZoom picks how far the USGS map goes for each street-map detail level.
// Zoom 15 (1:18,000) already shows the 1:24,000 contours and trails; 16 is the sharpest.
func usgsZoom(maxzoom int) int {
	switch {
	case maxzoom >= 15:
		return 16
	case maxzoom >= 12:
		return 15
	default:
		return 12
	}
}

type tileRef struct {
	id      uint64
	z       uint8
	x, y    uint32
	off     uint64 // in the download's data file
	n       uint32 // 0 = USGS has no tile here
	fetched bool
}

func lonToTileX(lon float64, z int) uint32 {
	n := float64(uint64(1) << z)
	x := math.Floor((lon + 180) / 360 * n)
	return uint32(math.Max(0, math.Min(n-1, x)))
}

func latToTileY(lat float64, z int) uint32 {
	n := float64(uint64(1) << z)
	r := lat * math.Pi / 180
	y := math.Floor((1 - math.Log(math.Tan(r)+1/math.Cos(r))/math.Pi) / 2 * n)
	return uint32(math.Max(0, math.Min(n-1, y)))
}

// tilesFor lists every tile from zoom 0 to maxz that touches any of the rectangles, in PMTiles order.
func tilesFor(rects []MapRect, maxz int, limit int) ([]tileRef, error) {
	// Quick count first (overlapping areas counted twice), so huge areas are refused at once.
	var upper int64
	for z := 0; z <= maxz; z++ {
		for _, r := range rects {
			upper += int64(lonToTileX(r[2], z)-lonToTileX(r[0], z)+1) * int64(latToTileY(r[1], z)-latToTileY(r[3], z)+1)
		}
	}
	if upper > int64(limit) {
		return nil, errTooManyTiles
	}
	seen := make(map[uint64]bool, upper)
	out := make([]tileRef, 0, upper)
	for z := 0; z <= maxz; z++ {
		for _, r := range rects {
			x0, x1 := lonToTileX(r[0], z), lonToTileX(r[2], z)
			y0, y1 := latToTileY(r[3], z), latToTileY(r[1], z)
			for x := x0; x <= x1; x++ {
				for y := y0; y <= y1; y++ {
					id := zxyToTileID(uint8(z), x, y)
					if !seen[id] {
						seen[id] = true
						out = append(out, tileRef{id: id, z: uint8(z), x: x, y: y})
					}
				}
			}
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].id < out[b].id })
	return out, nil
}

var errTooManyTiles = fmt.Errorf("the USGS topo map for this area is too big for one download (over %d tiles); pick a smaller area or a lower detail", usgsMaxTiles)

// usCoverage is where USGS Topo has a map: the lower 48, Alaska (both sides of
// the date line), Hawaii, Puerto Rico and the Virgin Islands, Guam and the Marianas.
var usCoverage = []MapRect{
	{-124.9, 24.4, -66.8, 49.5}, {-179.3, 51.1, -129.8, 71.6}, {172.3, 51.2, 180, 53.2},
	{-160.4, 18.8, -154.7, 22.4}, {-68, 17.6, -64.5, 18.6}, {144.5, 13.1, 146.1, 20.6},
}

// usgsRects trims the picked areas to the parts USGS covers.
func usgsRects(rects []MapRect) []MapRect {
	var out []MapRect
	for _, r := range rects {
		for _, c := range usCoverage {
			i := MapRect{math.Max(r[0], c[0]), math.Max(r[1], c[1]), math.Min(r[2], c[2]), math.Min(r[3], c[3])}
			if i[0] < i[2] && i[1] < i[3] {
				out = append(out, i)
			}
		}
	}
	return out
}

// EstimateUSGS returns how many tiles the USGS map needs and a rough size (0 outside the US).
func EstimateUSGS(rects []MapRect, maxzoom int) (tiles int, bytes int64, err error) {
	rects = usgsRects(rects)
	if len(rects) == 0 {
		return 0, 0, nil
	}
	ts, err := tilesFor(rects, usgsZoom(maxzoom), usgsMaxTiles)
	if err != nil {
		return 0, 0, err
	}
	return len(ts), int64(len(ts)) * usgsAvgTileBytes, nil
}

// usgsProgress is the download's on-disk state, so a stopped download resumes:
// <temp>\usgs-<file>.data holds tile bytes, .index holds one 20-byte record per finished tile.
type usgsProgress struct {
	data, index *os.File
	mu          sync.Mutex
	end         uint64
}

func openUSGSProgress(base string, tiles []tileRef) (*usgsProgress, int, error) {
	data, err := os.OpenFile(base+".data", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, 0, err
	}
	index, err := os.OpenFile(base+".index", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		data.Close()
		return nil, 0, err
	}
	st, _ := data.Stat()
	p := &usgsProgress{data: data, index: index, end: uint64(st.Size())}
	pos := map[uint64]int{}
	for i, t := range tiles {
		pos[t.id] = i
	}
	raw, _ := io.ReadAll(index)
	done := 0
	for i := 0; i+20 <= len(raw); i += 20 {
		id := binary.LittleEndian.Uint64(raw[i:])
		off := binary.LittleEndian.Uint64(raw[i+8:])
		n := binary.LittleEndian.Uint32(raw[i+16:])
		if k, ok := pos[id]; ok && off+uint64(n) <= p.end && !tiles[k].fetched {
			tiles[k].off, tiles[k].n, tiles[k].fetched = off, n, true
			done++
		}
	}
	index.Seek(int64(len(raw)/20*20), io.SeekStart)
	index.Truncate(int64(len(raw) / 20 * 20))
	return p, done, nil
}

func (p *usgsProgress) save(t *tileRef, b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	off := p.end
	if len(b) > 0 {
		if _, err := p.data.WriteAt(b, int64(off)); err != nil {
			return err
		}
		p.end += uint64(len(b))
	}
	var rec [20]byte
	binary.LittleEndian.PutUint64(rec[0:], t.id)
	binary.LittleEndian.PutUint64(rec[8:], off)
	binary.LittleEndian.PutUint32(rec[16:], uint32(len(b)))
	if _, err := p.index.Write(rec[:]); err != nil {
		return err
	}
	t.off, t.n, t.fetched = off, uint32(len(b)), true
	return nil
}

func (p *usgsProgress) Close() {
	p.data.Close()
	p.index.Close()
}

// fetchUSGSTile gets one tile, retrying when USGS is busy. A nil slice means there is no tile there.
func (d *Downloader) fetchUSGSTile(ctx context.Context, t tileRef) ([]byte, error) {
	u := strings.NewReplacer("{z}", fmt.Sprint(t.z), "{x}", fmt.Sprint(t.x), "{y}", fmt.Sprint(t.y)).Replace(usgsTopoTiles)
	wait := time.Second
	var last error
	for try := 0; try < 5; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		req.Header.Set("User-Agent", userAgent)
		resp, err := d.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			continue
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK && err == nil:
			if len(b) == 0 || !(isJPEG(b) || isPNG(b)) {
				return []byte{}, nil // not an image: treat as no tile
			}
			return b, nil
		case resp.StatusCode == http.StatusNotFound:
			return []byte{}, nil
		default:
			last = fmt.Errorf("USGS answered %s", resp.Status)
		}
	}
	return nil, last
}

func isJPEG(b []byte) bool { return len(b) > 3 && b[0] == 0xFF && b[1] == 0xD8 }
func isPNG(b []byte) bool  { return len(b) > 8 && string(b[1:4]) == "PNG" }

// downloadUSGS fetches the USGS Topo tiles for a job and saves lantern\maps\usgs-topo\<file>.
func (d *Downloader) downloadUSGS(ctx context.Context, j *Job, base, total int64) error {
	maxz := usgsZoom(j.MaxZoom)
	rects := usgsRects(j.Rects)
	if len(rects) == 0 {
		return nil // nothing in the US: street map only
	}
	tiles, err := tilesFor(rects, maxz, usgsMaxTiles)
	if err != nil {
		return err
	}
	work := filepath.Join(d.p.Temp, "usgs-"+strings.TrimSuffix(j.File, ".pmtiles"))
	prog, done, err := openUSGSProgress(work, tiles)
	if err != nil {
		return err
	}
	defer prog.Close()

	var (
		finished = int64(done)
		failed   int64
		bytesNow = int64(prog.end)
		next     = make(chan int)
		wg       sync.WaitGroup
		saveErr  error
		errOnce  sync.Once
	)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	for w := 0; w < usgsWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				b, err := d.fetchUSGSTile(ctx, tiles[i])
				if err != nil {
					if ctx.Err() == nil {
						atomic.AddInt64(&failed, 1)
					}
					continue
				}
				if err := prog.save(&tiles[i], b); err != nil {
					errOnce.Do(func() { saveErr = err; stop() })
					continue
				}
				atomic.AddInt64(&finished, 1)
				atomic.AddInt64(&bytesNow, int64(len(b)))
			}
		}()
	}

	// Progress: show bytes, estimating the total from the tiles so far.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	stopTick := make(chan struct{})
	go func() {
		lastB, lastT, speed := atomic.LoadInt64(&bytesNow), time.Now(), 0.0
		for {
			select {
			case <-stopTick:
				return
			case <-tick.C:
				f, b := atomic.LoadInt64(&finished), atomic.LoadInt64(&bytesNow)
				est := int64(len(tiles)) * usgsAvgTileBytes
				if f > 200 {
					est = b * int64(len(tiles)) / f
				}
				speed = speed*0.7 + float64(b-lastB)/time.Since(lastT).Seconds()*0.3
				lastB, lastT = b, time.Now()
				d.setStep(j, fmt.Sprintf("Downloading the USGS topo map: %s of %s tiles", commas(f), commas(int64(len(tiles)))))
				d.setProgress(j, base+b, max(total, base+est), speed)
			}
		}
	}()

feed:
	for i := range tiles {
		if tiles[i].fetched {
			continue
		}
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	close(stopTick)
	if saveErr != nil {
		return saveErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%s USGS tiles couldn't be downloaded (their server may be busy). Start the map again: it keeps what it has and only gets the missing tiles", commas(failed))
	}

	d.setStep(j, "Saving the USGS topo map")
	dest := filepath.Join(d.p.Maps, "usgs-topo", j.File)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".part"
	bounds := unionRect(rects)
	if err := writePMTiles(tmp, tiles, prog.data, 3, bounds, map[string]any{
		"name": "USGS Topo", "attribution": "USGS The National Map", "type": "baselayer", "format": "jpg",
	}); err != nil {
		os.Remove(tmp)
		return err
	}
	os.Remove(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	prog.Close()
	os.Remove(work + ".data")
	os.Remove(work + ".index")
	return nil
}

func unionRect(rs []MapRect) MapRect {
	u := rs[0]
	for _, r := range rs[1:] {
		u = MapRect{math.Min(u[0], r[0]), math.Min(u[1], r[1]), math.Max(u[2], r[2]), math.Max(u[3], r[3])}
	}
	return u
}

func commas(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

var errNoTiles = errors.New("USGS had no map tiles for this area (the USGS topo map covers the United States)")
