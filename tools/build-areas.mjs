// Builds lantern/web/lib/areas.json: the countries and states/provinces people can pick
// on the Downloads page. Each area has a few rectangles that together cover it (used for
// `pmtiles extract --region`) and a simplified outline (drawn on the picker map).
// Source: Natural Earth (public domain).
import fs from 'node:fs';
import { execFileSync } from 'node:child_process';

// Usage: node tools/build-areas.mjs <folder with the Natural Earth geojson files> web/lib/areas.json
// Needs: npm i mapshaper. Data: ne_50m_admin_0_countries.geojson and ne_10m_admin_1_states_provinces.geojson
// from https://github.com/nvkelso/natural-earth-vector/tree/master/geojson
const DATA = process.argv[2];
const OUT = process.argv[3];
const SUBDIVIDE = { US: 'United States', CA: 'Canada', MX: 'Mexico', AU: 'Australia' };

const read = f => JSON.parse(fs.readFileSync(f, 'utf8'));
const countries = read(`${DATA}/ne_50m_admin_0_countries.geojson`).features;
const admin1 = read(`${DATA}/ne_10m_admin_1_states_provinces.geojson`).features
  .filter(f => SUBDIVIDE[f.properties.iso_a2]);

function parts(geom) {
  return geom.type === 'Polygon' ? [geom.coordinates] : geom.coordinates;
}
function bboxOf(poly) {
  let b = [180, 90, -180, -90];
  for (const [x, y] of poly[0]) { b = [Math.min(b[0], x), Math.min(b[1], y), Math.max(b[2], x), Math.max(b[3], y)]; }
  return b;
}
const area = b => (b[2] - b[0]) * (b[3] - b[1]);
const union = (a, b) => [Math.min(a[0], b[0]), Math.min(a[1], b[1]), Math.max(a[2], b[2]), Math.max(a[3], b[3])];
const overlaps = (a, b) => a[0] <= b[2] && b[0] <= a[2] && a[1] <= b[3] && b[1] <= a[3];

// Rectangles that cover every part of an area, merged down to a handful.
function rects(geom, maxRects = 10) {
  const PAD = 0.03; // about 3 km, so border towns aren't cut off
  let rs = parts(geom).map(bboxOf).map(b => [
    Math.max(-180, b[0] - PAD), Math.max(-85, b[1] - PAD), Math.min(180, b[2] + PAD), Math.min(85, b[3] + PAD)]);
  const canMerge = (a, b) => { const u = union(a, b); return u[2] - u[0] <= 180; };
  for (;;) {
    let best = null;
    for (let i = 0; i < rs.length; i++) for (let j = i + 1; j < rs.length; j++) {
      if (!canMerge(rs[i], rs[j])) continue;
      const u = union(rs[i], rs[j]);
      const cost = area(u) - area(rs[i]) - area(rs[j]);
      const free = overlaps(rs[i], rs[j]) || area(u) <= 1.25 * (area(rs[i]) + area(rs[j])) || area(u) < 0.05;
      if ((free || rs.length > maxRects) && (!best || cost < best.cost)) best = { i, j, u, cost };
    }
    if (!best) break;
    rs = rs.filter((_, k) => k !== best.i && k !== best.j);
    rs.push(best.u);
  }
  const r3 = v => Math.round(v * 1000) / 1000;
  return rs.map(b => b.map(r3)).sort((a, b) => area(b) - area(a));
}

const slug = s => s.normalize('NFD').replace(/[̀-ͯ]/g, '').toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
const areas = [];
const outline = [];

for (const f of countries) {
  const p = f.properties;
  if (p.ADMIN === 'Antarctica') continue;
  const iso2 = p.ISO_A2_EH !== '-99' ? p.ISO_A2_EH : p.ISO_A2;
  const nm = (p.NAME_EN || p.ADMIN).replace('United States of America', 'United States');
  const id = 'c-' + slug(nm);
  areas.push({ id, name: nm, group: p.CONTINENT, kind: 'country', iso2, rects: rects(f.geometry) });
  outline.push({ type: 'Feature', properties: { id, level: 0 }, geometry: f.geometry });
}
for (const f of admin1) {
  const p = f.properties;
  const country = SUBDIVIDE[p.iso_a2];
  const nm = p.iso_a2 === 'US' ? p.name : (p.name_en || p.name || p.gn_name || p.woe_name);
  if (!nm) continue; // a few unnamed slivers
  const id = 's-' + p.iso_a2.toLowerCase() + '-' + slug(nm);
  areas.push({ id, name: nm, group: country, kind: (p.type_en || 'state').toLowerCase(), rects: rects(f.geometry) });
  outline.push({ type: 'Feature', properties: { id, level: 1 }, geometry: f.geometry });
}

// Simplify the outlines with mapshaper; they only need to look right on a small picker map.
fs.writeFileSync('/tmp/outline-in.json', JSON.stringify({ type: 'FeatureCollection', features: outline }));
execFileSync('npx', ['mapshaper', '/tmp/outline-in.json', '-simplify', 'visvalingam', '4%', 'keep-shapes',
  '-filter-slivers', 'min-area=20km2', '-o', 'precision=0.01', 'format=geojson', '/tmp/outline-out.json'], { stdio: 'inherit' });
const simple = read('/tmp/outline-out.json');

areas.sort((a, b) => a.group.localeCompare(b.group) || a.name.localeCompare(b.name));
const out = { source: 'Natural Earth (public domain), simplified', areas, outlines: simple };
fs.writeFileSync(OUT, JSON.stringify(out));
console.log(areas.length, 'areas,', (fs.statSync(OUT).size / 1024).toFixed(0), 'KB');
for (const id of ['s-us-oklahoma', 'c-united-states', 's-us-alaska', 'c-russia', 'c-fiji', 's-us-hawaii']) {
  const a = areas.find(x => x.id === id); console.log(id, a ? JSON.stringify(a.rects) : 'MISSING');
}
