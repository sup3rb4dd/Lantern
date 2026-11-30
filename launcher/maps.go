package main

// Offline maps: the person picks one or more areas (countries, states, or boxes
// they draw) and a level of detail. Lantern cuts that area out of the newest
// Protomaps world map (OpenStreetMap data) and, if asked, out of Mapterhorn's
// world elevation map for hillshading and contour lines.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var terrainSource = envOr("LANTERN_TERRAIN_SOURCE", "https://download.mapterhorn.com/planet.pmtiles")

// Mapterhorn's world-wide layer goes to zoom 12 (about 20 m per pixel), plenty for contours.
const terrainMaxZoom = 12

// MapRect is west, south, east, north in degrees.
type MapRect [4]float64

var mapFileRe = regexp.MustCompile(`[^a-z0-9]+`)

// mapFileName turns a map's name ("Oklahoma + Texas") into a safe file name.
func mapFileName(title string) string {
	s := strings.Trim(mapFileRe.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "-")
	}
	if s == "" {
		s = "map-" + time.Now().Format("20060102-150405")
	}
	return s + ".pmtiles"
}

// prepareMapJob checks a map request and fills in its title and file name.
func prepareMapJob(j *Job) error {
	if len(j.Rects) == 0 {
		return errors.New("pick at least one area for the map")
	}
	if len(j.Rects) > 400 {
		return errors.New("too many areas in one map; split it into a few maps")
	}
	for _, r := range j.Rects {
		for _, v := range r {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return errors.New("bad map area")
			}
		}
		if r[0] < -180 || r[2] > 180 || r[1] < -85.06 || r[3] > 85.06 || r[0] >= r[2] || r[1] >= r[3] {
			return errors.New("bad map area: boxes are west,south,east,north in degrees")
		}
	}
	if j.MaxZoom < 4 || j.MaxZoom > 15 {
		j.MaxZoom = 15
	}
	j.Title = strings.TrimSpace(j.Title)
	if j.Title == "" {
		j.Title = "Map"
	}
	if len(j.Title) > 80 {
		j.Title = j.Title[:80]
	}
	j.File = mapFileName(j.Title)
	return nil
}

func terrainZoom(maxzoom int) int {
	if maxzoom > terrainMaxZoom {
		return terrainMaxZoom
	}
	return maxzoom
}

// regionGeoJSON is the area outline pmtiles extract cuts to.
func regionGeoJSON(rects []MapRect) []byte {
	polys := make([][][][2]float64, len(rects))
	for i, r := range rects {
		polys[i] = [][][2]float64{{{r[0], r[1]}, {r[2], r[1]}, {r[2], r[3]}, {r[0], r[3]}, {r[0], r[1]}}}
	}
	b, _ := json.Marshal(map[string]any{
		"type": "Feature", "properties": map[string]any{},
		"geometry": map[string]any{"type": "MultiPolygon", "coordinates": polys},
	})
	return b
}

var (
	pmtilesMu   sync.Mutex // one download of the pmtiles tool at a time
	buildMu     sync.Mutex
	buildURL    string
	buildLooked time.Time
)

// cachedLatestBuild avoids probing build.protomaps.com on every size check.
func (d *Downloader) cachedLatestBuild(ctx context.Context) (string, error) {
	buildMu.Lock()
	defer buildMu.Unlock()
	if buildURL != "" && time.Since(buildLooked) < 3*time.Hour {
		return buildURL, nil
	}
	u, err := d.latestBuild(ctx)
	if err != nil {
		return "", err
	}
	buildURL, buildLooked = u, time.Now()
	return u, nil
}

func (d *Downloader) ensurePmtilesLocked(ctx context.Context, j *Job) error {
	pmtilesMu.Lock()
	defer pmtilesMu.Unlock()
	return d.ensurePmtiles(ctx, j)
}

// writeRegion saves the area outline for pmtiles extract and returns its path.
func (d *Downloader) writeRegion(rects []MapRect) (string, error) {
	f, err := os.CreateTemp(d.p.Temp, "area-*.geojson")
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.Write(regionGeoJSON(rects))
	return f.Name(), err
}

// dryRun asks pmtiles how big an extract will be, without downloading it.
func (d *Downloader) dryRun(ctx context.Context, src, region string, maxzoom int) (int64, error) {
	args := []string{"extract", src, filepath.Join(d.p.Temp, "dry.pmtiles"),
		"--region=" + region, "--maxzoom=" + strconv.Itoa(maxzoom), "--dry-run"}
	cmd := exec.CommandContext(ctx, d.pmtilesExe(), args...)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if m := sizeRe.FindStringSubmatch(string(out)); m != nil {
		return parseHumanSize(m[1], m[2]), nil
	}
	if err != nil {
		return 0, fmt.Errorf("couldn't measure the map: %v", err)
	}
	return 0, nil
}

// EstimateMap measures a map before it's downloaded (for the size shown on the Downloads page).
func (d *Downloader) EstimateMap(ctx context.Context, j Job) (vector, terrain int64, err error) {
	if err := prepareMapJob(&j); err != nil {
		return 0, 0, err
	}
	if err := d.ensurePmtilesLocked(ctx, &Job{}); err != nil {
		return 0, 0, err
	}
	src, err := d.cachedLatestBuild(ctx)
	if err != nil {
		return 0, 0, err
	}
	region, err := d.writeRegion(j.Rects)
	if err != nil {
		return 0, 0, err
	}
	defer os.Remove(region)
	if vector, err = d.dryRun(ctx, src, region, j.MaxZoom); err != nil {
		return 0, 0, err
	}
	if j.Terrain {
		if terrain, err = d.dryRun(ctx, terrainSource, region, terrainZoom(j.MaxZoom)); err != nil {
			return vector, 0, fmt.Errorf("couldn't reach the elevation map at mapterhorn.com: %w", err)
		}
	}
	return vector, terrain, nil
}

func (d *Downloader) runMap(ctx context.Context, j *Job) error {
	if err := d.ensurePmtilesLocked(ctx, j); err != nil {
		return err
	}
	if err := d.ensureMapAssets(ctx, j); err != nil {
		return err
	}
	d.setProgress(j, 0, 0, 0)
	d.setStep(j, "Finding the newest world map")
	src, err := d.cachedLatestBuild(ctx)
	if err != nil {
		return err
	}
	region, err := d.writeRegion(j.Rects)
	if err != nil {
		return err
	}
	defer os.Remove(region)

	d.setStep(j, "Measuring the map area")
	vecSize, _ := d.dryRun(ctx, src, region, j.MaxZoom)
	var terSize int64
	if j.Terrain {
		terSize, _ = d.dryRun(ctx, terrainSource, region, terrainZoom(j.MaxZoom))
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if need := vecSize + terSize; need > 0 {
		if free, _ := freeSpace(d.p.Root); free > 0 && uint64(need) > free {
			return fmt.Errorf("not enough space: this map needs about %s, only %s free",
				humanBytes(need), humanBytes(int64(free)))
		}
	}
	total := vecSize + terSize

	d.setStep(j, "Downloading streets, places and water")
	if err := d.extract(ctx, j, src, region, j.MaxZoom, filepath.Join(d.p.Maps, j.File), 0, total); err != nil {
		return err
	}
	if j.Terrain {
		done := int64(0)
		if st, err := os.Stat(filepath.Join(d.p.Maps, j.File)); err == nil {
			done = st.Size()
		}
		d.setStep(j, "Downloading elevation for hills and contour lines")
		dest := filepath.Join(d.p.Maps, "terrain", j.File)
		if err := d.extract(ctx, j, terrainSource, region, terrainZoom(j.MaxZoom), dest, done, done+terSize); err != nil {
			return fmt.Errorf("the street map was saved, but the elevation download failed: %w", err)
		}
	}
	d.setStep(j, "Finished")
	return nil
}

// extract runs pmtiles extract into dest, showing progress as base+bytes written of total.
func (d *Downloader) extract(ctx context.Context, j *Job, src, region string, maxzoom int, dest string, base, total int64) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(d.p.Temp, filepath.Base(filepath.Dir(dest))+"-"+filepath.Base(dest))
	os.Remove(tmp)
	cmd := exec.CommandContext(ctx, d.pmtilesExe(), "extract", src, tmp,
		"--region="+region, "--maxzoom="+strconv.Itoa(maxzoom))
	hideWindow(cmd)
	logf, _ := os.OpenFile(filepath.Join(d.p.Data, "maps.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logf != nil {
		fmt.Fprintf(logf, "\n%s extract %s -> %s (z%d)\n", time.Now().Format(time.RFC3339), src, dest, maxzoom)
		cmd.Stdout, cmd.Stderr = logf, logf
		defer logf.Close()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	attachToJob(cmd)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var last int64
	lastT := time.Now()
	speed := 0.0
	for {
		select {
		case err := <-done:
			if ctx.Err() != nil {
				os.Remove(tmp)
				return ctx.Err()
			}
			if err != nil {
				return fmt.Errorf("map download failed (details in lantern\\maps.log): %v", err)
			}
			d.setStep(j, "Saving")
			terrainCache.forget(dest)
			os.Remove(dest)
			if err := os.Rename(tmp, dest); err != nil {
				return err
			}
			if st, err := os.Stat(dest); err == nil {
				d.setProgress(j, base+st.Size(), max(total, base+st.Size()), 0)
			}
			return nil
		case <-tick.C:
			if st, err := os.Stat(tmp); err == nil {
				cur := st.Size()
				inst := float64(cur-last) / time.Since(lastT).Seconds()
				speed = speed*0.7 + inst*0.3
				last, lastT = cur, time.Now()
				d.setProgress(j, base+cur, total, speed)
			}
		}
	}
}

// ---------- terrain tiles for the map page ----------

// terrainTiles serves elevation tiles from every lantern\maps\terrain\*.pmtiles
// as /terrain-tiles/z/x/y, so hillshading and contour lines work across all
// downloaded areas at once.
type terrainTiles struct {
	mu      sync.Mutex
	readers map[string]*terrainFile
}

type terrainFile struct {
	r    *pmReader
	size int64
	mod  time.Time
}

var terrainCache = &terrainTiles{readers: map[string]*terrainFile{}}

func (t *terrainTiles) forget(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if tf, ok := t.readers[path]; ok {
		tf.r.Close()
		delete(t.readers, path)
	}
}

// open returns readers for the current terrain files, reopening any that changed.
func (t *terrainTiles) open(dir string) []*pmReader {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.pmtiles"))
	t.mu.Lock()
	defer t.mu.Unlock()
	seen := map[string]bool{}
	var out []*pmReader
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		seen[p] = true
		tf := t.readers[p]
		if tf == nil || tf.size != st.Size() || !tf.mod.Equal(st.ModTime()) {
			if tf != nil {
				tf.r.Close()
			}
			r, err := openPMTiles(p)
			if err != nil {
				delete(t.readers, p)
				continue
			}
			tf = &terrainFile{r: r, size: st.Size(), mod: st.ModTime()}
			t.readers[p] = tf
		}
		out = append(out, tf.r)
	}
	for p, tf := range t.readers {
		if !seen[p] {
			tf.r.Close()
			delete(t.readers, p)
		}
	}
	return out
}

func (t *terrainTiles) handler(dir string) http.Handler {
	re := regexp.MustCompile(`^/terrain-tiles/(\d+)/(\d+)/(\d+)(\.\w+)?$`)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := re.FindStringSubmatch(r.URL.Path)
		if m == nil {
			http.NotFound(w, r)
			return
		}
		z, _ := strconv.Atoi(m[1])
		x, _ := strconv.ParseUint(m[2], 10, 32)
		y, _ := strconv.ParseUint(m[3], 10, 32)
		if z > 24 || x >= 1<<z || y >= 1<<z {
			http.NotFound(w, r)
			return
		}
		for _, rd := range t.open(dir) {
			b, err := rd.Tile(uint8(z), uint32(x), uint32(y))
			if err != nil || b == nil {
				continue
			}
			if rd.h.TileCompression == 2 {
				w.Header().Set("Content-Encoding", "gzip")
			}
			w.Header().Set("Content-Type", pmContentType(rd.h.TileType))
			w.Header().Set("Cache-Control", "max-age=3600")
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	})
}

// terrainInfo lists the terrain files and their highest zoom, for the map page.
func terrainInfo(dir string) map[string]any {
	maxz := 0
	files := []string{}
	for _, r := range terrainCache.open(dir) {
		if int(r.h.MaxZoom) > maxz {
			maxz = int(r.h.MaxZoom)
		}
	}
	for _, f := range listFiles(dir, ".pmtiles") {
		files = append(files, f.File)
	}
	return map[string]any{"files": files, "maxzoom": maxz}
}
