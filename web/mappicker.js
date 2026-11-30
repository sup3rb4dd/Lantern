// Map area picker for the Downloads page: click countries and states on a small
// outline map, search for them by name, or draw boxes. The picked areas are
// downloaded together as one map. Outlines come from lib/areas.json (Natural Earth).
const MapPicker = (() => {
  const $ = id => document.getElementById(id);
  const cssVar = n => getComputedStyle(document.documentElement).getPropertyValue(n).trim();
  let areas = [], byId = new Map(), picked = [], boxes = 0, map = null, drawing = false, draft = null;
  let opts = {};

  const WORLD = { id: 'world', name: 'Whole world', group: 'World', kind: 'world', rects: [[-180, -85, 180, 85]] };

  function defaultName() {
    if (!picked.length) return '';
    const names = picked.map(p => p.name);
    return names.length <= 3 ? names.join(' + ') : names[0] + ' + ' + (names.length - 1) + ' more';
  }
  function detail() { return +document.querySelector('input[name=detail]:checked').value; }
  function job() {
    return { kind: 'map', title: $('mapName').value.trim() || defaultName(),
      rects: picked.flatMap(p => p.rects), maxzoom: detail(), topo: $('usgsOn').checked };
  }

  function render() {
    $('picked').innerHTML = picked.length ? picked.map((p, i) =>
      `<button type="button" class="chip" data-unpick="${i}" title="${Lantern.esc((p.where ? 'Drawn box ' + p.where + '. ' : '') + 'Click to remove')}">${Lantern.esc(p.name)} ✕</button>`).join('')
      : '<span class="muted small">Nothing picked yet.</span>';
    $('mapName').placeholder = defaultName() || 'Named after the areas you pick';
    $('sizeBtn').disabled = $('mapDlBtn').disabled = !picked.length;
    $('mapSize').textContent = picked.length ? 'Size: press Check size to measure (needs internet).' : 'Size: pick an area, then check the size.';
    if (picked.length && detail() === 15 && picked.some(p => p.kind === 'world' || p.kind === 'country' && ['Russia', 'Canada', 'United States', 'China', 'Brazil', 'Australia'].includes(p.name))) {
      $('mapSize').textContent += ' Street level for a large country is very big; Roads or Overview is much smaller.';
    }
    const nonUS = picked.filter(p => p.kind === 'country' ? p.name !== 'United States' : p.kind === 'world' || (!p.box && p.group !== 'United States'));
    if ($('usgsOn').checked && picked.length && nonUS.length) {
      $('mapSize').textContent += ` The USGS Topo map only covers the United States, so ${nonUS.map(p => p.name).join(', ')} will have the street map only.`;
    }
    if (!map || !map.getSource('boxes')) return;
    const ids = picked.filter(p => !p.box).map(p => p.id);
    map.setFilter('picked-fill', ['in', ['get', 'id'], ['literal', ids]]);
    map.setFilter('picked-line', ['in', ['get', 'id'], ['literal', ids]]);
    map.getSource('boxes').setData(boxFeatures(picked.filter(p => p.box || p.kind === 'world')));
  }

  function boxFeatures(list) {
    return { type: 'FeatureCollection', features: list.flatMap(p => p.rects.map(r => ({ type: 'Feature', properties: {},
      geometry: { type: 'Polygon', coordinates: [[[r[0], r[1]], [r[2], r[1]], [r[2], r[3]], [r[0], r[3]], [r[0], r[1]]]] } }))) };
  }

  function toggle(a) {
    const i = picked.findIndex(p => p.id === a.id);
    if (i >= 0) picked.splice(i, 1); else picked.push(a);
    render();
  }

  function search(q) {
    q = q.trim().toLowerCase();
    if (!q) { $('areaHits').innerHTML = ''; return; }
    const list = [WORLD, ...areas].filter(a => a.name.toLowerCase().includes(q) || a.group.toLowerCase() === q)
      .sort((a, b) => (a.name.toLowerCase().startsWith(q) ? 0 : 1) - (b.name.toLowerCase().startsWith(q) ? 0 : 1)).slice(0, 40);
    $('areaHits').innerHTML = list.length ? list.map(a => {
      const on = picked.some(p => p.id === a.id);
      return `<button type="button" class="btn ghost small" style="text-align:left;justify-content:flex-start;width:100%" data-area="${a.id}">
        ${on ? '✓ ' : '+ '}${Lantern.esc(a.name)} <span class="muted">· ${Lantern.esc(a.kind === 'country' ? a.group : a.group + ' ' + a.kind)}</span></button>`;
    }).join('') : '<p class="muted small">No area by that name. Try a state, province or country, or draw a box on the map.</p>';
  }

  function zoomTo(a) {
    if (!map || !a.rects.length || a.kind === 'world') return;
    const r = a.rects[0];
    map.fitBounds([[r[0], r[1]], [r[2], r[3]]], { padding: 30, maxZoom: 7 });
  }

  function setupMap() {
    const style = {
      version: 8,
      sources: {
        outlines: { type: 'geojson', data: outlines },
        boxes: { type: 'geojson', data: boxFeatures([]) },
        draft: { type: 'geojson', data: boxFeatures([]) },
      },
      layers: [
        { id: 'bg', type: 'background', paint: { 'background-color': cssVar('--bg') || '#000' } },
        { id: 'countries-fill', type: 'fill', source: 'outlines', filter: ['==', ['get', 'level'], 0],
          paint: { 'fill-color': cssVar('--panel') || '#020802', 'fill-opacity': 1 } },
        { id: 'states-fill', type: 'fill', source: 'outlines', minzoom: 3, filter: ['==', ['get', 'level'], 1],
          paint: { 'fill-color': cssVar('--panel') || '#020802', 'fill-opacity': 0.01 } },
        { id: 'hover-fill', type: 'fill', source: 'outlines', filter: ['==', ['get', 'id'], ''],
          paint: { 'fill-color': cssVar('--dim') || '#2E8B2E', 'fill-opacity': 0.35 } },
        { id: 'picked-fill', type: 'fill', source: 'outlines', filter: ['in', ['get', 'id'], ['literal', []]],
          paint: { 'fill-color': cssVar('--accent') || '#39FF14', 'fill-opacity': 0.35 } },
        { id: 'states-line', type: 'line', source: 'outlines', minzoom: 3, filter: ['==', ['get', 'level'], 1],
          paint: { 'line-color': cssVar('--grid') || '#0E3A0E', 'line-width': 0.7 } },
        { id: 'countries-line', type: 'line', source: 'outlines', filter: ['==', ['get', 'level'], 0],
          paint: { 'line-color': cssVar('--dim') || '#2E8B2E', 'line-width': 0.8 } },
        { id: 'picked-line', type: 'line', source: 'outlines', filter: ['in', ['get', 'id'], ['literal', []]],
          paint: { 'line-color': cssVar('--accent') || '#39FF14', 'line-width': 1.5 } },
        { id: 'boxes-fill', type: 'fill', source: 'boxes', paint: { 'fill-color': cssVar('--accent') || '#39FF14', 'fill-opacity': 0.2 } },
        { id: 'boxes-line', type: 'line', source: 'boxes', paint: { 'line-color': cssVar('--accent') || '#39FF14', 'line-width': 1.5 } },
        { id: 'draft-line', type: 'line', source: 'draft', paint: { 'line-color': cssVar('--warn') || '#FFB000', 'line-width': 2, 'line-dasharray': [2, 1] } },
      ],
    };
    map = new maplibregl.Map({ container: 'pickMap', style, center: [-40, 30], zoom: 0.8, maxZoom: 10,
      renderWorldCopies: false, attributionControl: false, dragRotate: false, pitchWithRotate: false });
    map.addControl(new maplibregl.NavigationControl({ showCompass: false }), 'top-right');
    map.touchZoomRotate.disableRotation();

    const tip = document.createElement('div');
    tip.style.cssText = 'position:absolute;pointer-events:none;z-index:3;padding:3px 7px;font-size:12px;background:var(--panel);color:var(--accent);border:1px solid var(--dim);display:none';
    $('pickMap').appendChild(tip);

    const hit = e => {
      const f = map.queryRenderedFeatures(e.point, { layers: ['states-fill', 'countries-fill'] });
      return f.find(x => x.properties.level === 1) || f[0];
    };
    map.on('mousemove', e => {
      if (drawing) return;
      const f = hit(e);
      map.setFilter('hover-fill', ['==', ['get', 'id'], f ? f.properties.id : '']);
      map.getCanvas().style.cursor = f ? 'pointer' : '';
      const a = f && byId.get(f.properties.id);
      if (a) {
        tip.textContent = a.name + (picked.some(p => p.id === a.id) ? ' ✓' : '');
        tip.style.left = (e.point.x + 12) + 'px'; tip.style.top = (e.point.y + 12) + 'px'; tip.style.display = 'block';
      } else tip.style.display = 'none';
    });
    map.on('mouseout', () => { tip.style.display = 'none'; map.setFilter('hover-fill', ['==', ['get', 'id'], '']); });
    map.on('click', e => {
      if (drawing) return;
      const f = hit(e);
      const a = f && byId.get(f.properties.id);
      if (a) toggle(a);
    });

    // Drawing a box: press, drag, release (mouse or finger).
    const startDraw = e => {
      if (!drawing) return;
      e.preventDefault();
      draft = { a: e.lngLat, b: e.lngLat };
    };
    const moveDraw = e => {
      if (!drawing || !draft) return;
      draft.b = e.lngLat;
      map.getSource('draft').setData(boxFeatures([{ rects: [rectOf(draft)] }]));
    };
    const endDraw = () => {
      if (!drawing || !draft) return;
      const r = rectOf(draft);
      draft = null;
      map.getSource('draft').setData(boxFeatures([]));
      setDrawing(false);
      if (r[2] - r[0] < 0.01 || r[3] - r[1] < 0.01) return; // a click, not a box
      boxes++;
      const c = [(r[1] + r[3]) / 2, (r[0] + r[2]) / 2];
      picked.push({ id: 'box-' + boxes, box: true, kind: 'box', name: 'Box ' + boxes,
        where: `around ${Math.abs(c[0]).toFixed(2)}°${c[0] >= 0 ? 'N' : 'S'}, ${Math.abs(c[1]).toFixed(2)}°${c[1] >= 0 ? 'E' : 'W'}`, rects: [r] });
      render();
    };
    map.on('mousedown', startDraw); map.on('touchstart', startDraw);
    map.on('mousemove', moveDraw); map.on('touchmove', moveDraw);
    map.on('mouseup', endDraw); map.on('touchend', endDraw);
    map.on('load', render);
  }

  function rectOf(d) {
    const cl = (v, lo, hi) => Math.min(hi, Math.max(lo, v));
    const r = [Math.min(d.a.lng, d.b.lng), Math.min(d.a.lat, d.b.lat), Math.max(d.a.lng, d.b.lng), Math.max(d.a.lat, d.b.lat)];
    return [cl(r[0], -180, 180), cl(r[1], -85, 85), cl(r[2], -180, 180), cl(r[3], -85, 85)].map(v => Math.round(v * 1000) / 1000);
  }

  function setDrawing(on) {
    drawing = on;
    if (!map) return;
    on ? map.dragPan.disable() : map.dragPan.enable();
    map.getCanvas().style.cursor = on ? 'crosshair' : '';
    $('drawBtn').textContent = on ? 'Cancel drawing' : 'Draw a box';
    $('pickHint').textContent = on ? 'Press and drag on the map to draw the area.' : 'Click a country or state to add it. Zoom in for states and provinces.';
  }

  async function checkSize() {
    const btn = $('sizeBtn');
    btn.disabled = true;
    $('mapSize').textContent = 'Measuring… this takes a few seconds.';
    try {
      const r = await Lantern.api('/api/map-estimate', job());
      if (r.error) {
        const u = r.estimate && r.estimate.usgsTiles ? ` (The USGS Topo part is ${r.estimate.usgsTiles.toLocaleString()} tiles, roughly ${Lantern.bytes(r.estimate.usgs)}.)` : '';
        $('mapSize').innerHTML = `<span style="color:var(--bad)">${Lantern.esc(r.error)}</span>${Lantern.esc(u)}`; return;
      }
      const total = r.vector + r.usgs;
      const free = opts.status()?.diskFree || 0;
      $('mapSize').innerHTML = `Size: about <b>${Lantern.bytes(total)}</b>` +
        (job().topo ? ` (streets ${Lantern.bytes(r.vector)}, USGS Topo roughly ${Lantern.bytes(r.usgs)} in ${r.usgsTiles.toLocaleString()} tiles)` : '') +
        (free ? (total > free ? ` · <span style="color:var(--bad)">more than the ${Lantern.bytes(free)} free</span>` : ` · fits (${Lantern.bytes(free)} free)`) : '');
    } catch (e) {
      $('mapSize').textContent = 'Couldn\'t measure: ' + e.message;
    } finally { btn.disabled = !picked.length; }
  }

  async function download() {
    const j = job();
    const file = j.title.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 60).replace(/-+$/, '') + '.pmtiles';
    if ((opts.status()?.maps || []).some(m => m.file === file) &&
        !confirm(`There's already a map called "${j.title}" on the drive. Replace it with this one?`)) return;
    const r = await opts.start(j);
    $('mapMsg').textContent = r && r.error ? r.error : 'Added to the downloads. You can pick more areas for another map.';
    $('mapMsg').style.color = r && r.error ? 'var(--bad)' : '';
  }

  let outlines = null;
  async function init(o) {
    opts = o;
    const data = await (await fetch('lib/areas.json')).json();
    areas = data.areas;
    outlines = data.outlines;
    byId = new Map(areas.map(a => [a.id, a]));
    setupMap();
    render();
    let t;
    $('areaFind').addEventListener('input', e => { clearTimeout(t); t = setTimeout(() => search(e.target.value), 150); });
    $('areaHits').addEventListener('click', e => {
      const b = e.target.closest('[data-area]'); if (!b) return;
      const a = b.dataset.area === 'world' ? WORLD : byId.get(b.dataset.area);
      const adding = !picked.some(p => p.id === a.id);
      toggle(a);
      if (adding) zoomTo(a);
      search($('areaFind').value);
    });
    $('picked').addEventListener('click', e => {
      const b = e.target.closest('[data-unpick]'); if (!b) return;
      picked.splice(+b.dataset.unpick, 1); render(); search($('areaFind').value);
    });
    $('drawBtn').onclick = () => setDrawing(!drawing);
    $('sizeBtn').onclick = checkSize;
    $('mapDlBtn').onclick = download;
    document.querySelectorAll('input[name=detail]').forEach(r => r.onchange = render);
    $('usgsOn').onchange = render;
  }
  return { init };
})();
