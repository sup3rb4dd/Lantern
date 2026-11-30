// Lantern's topographic map style: a soft, paper-map look (cream land, green
// woods, blue water, warm roads) with hillshading and contour lines in feet.
// Streets, water and places come from the Protomaps .pmtiles file; elevation
// comes from Mapterhorn tiles the launcher serves at /terrain-tiles/z/x/y.
const LanternTopo = (() => {
  const FLAVOR = {
    background: '#dcd8ce', earth: '#f3efe4',
    park_a: '#d5e6bd', park_b: '#c7deaa', wood_a: '#cfe1b6', wood_b: '#bcd59c', scrub_a: '#dfe9c8', scrub_b: '#d4e3b5',
    hospital: '#eedcd6', industrial: '#e3ddd3', school: '#ece3d3', pedestrian: '#eee9dd', glacier: '#f8f8f8',
    sand: '#efe6cc', beach: '#f2e8c6', aerodrome: '#e2dfd8', runway: '#d2cdc4', water: '#a9cbe3', zoo: '#d6e3c6', military: '#e6ded6',
    tunnel_other_casing: '#d8d2c6', tunnel_minor_casing: '#d8d2c6', tunnel_link_casing: '#d8d2c6', tunnel_major_casing: '#d8d2c6', tunnel_highway_casing: '#d8d2c6',
    tunnel_other: '#ebe6dc', tunnel_minor: '#ebe6dc', tunnel_link: '#ebe6dc', tunnel_major: '#ebe6dc', tunnel_highway: '#ebe6dc',
    pier: '#e2ddd2', buildings: '#d8cebe',
    minor_service_casing: '#cfc7b8', minor_casing: '#c8bfae', link_casing: '#c99a5e',
    major_casing_late: '#c9a65b', highway_casing_late: '#b9773c', major_casing_early: '#c9a65b', highway_casing_early: '#b9773c',
    other: '#a88f6c', minor_service: '#ffffff', minor_a: '#fbf8f2', minor_b: '#ffffff', link: '#f6c88a',
    major: '#fbe39a', highway: '#f2ab64', railway: '#8b8580', boundaries: '#9b8aa6',
    bridges_other_casing: '#cfc7b8', bridges_minor_casing: '#c8bfae', bridges_link_casing: '#c99a5e', bridges_major_casing: '#c9a65b', bridges_highway_casing: '#b9773c',
    bridges_other: '#a88f6c', bridges_minor: '#ffffff', bridges_link: '#f6c88a', bridges_major: '#fbe39a', bridges_highway: '#f2ab64',
    roads_label_minor: '#5f5850', roads_label_minor_halo: '#fbf8f2', roads_label_major: '#4f483f', roads_label_major_halo: '#fbf8f2',
    ocean_label: '#3f6f99', subplace_label: '#6b645b', subplace_label_halo: '#f3efe4', city_label: '#36322c', city_label_halo: '#f3efe4',
    state_label: '#8a7d93', state_label_halo: '#f3efe4', country_label: '#6c6178',
    address_label: '#8a8177', address_label_halo: '#fbf8f2',
    pois: { blue: '#2d7fae', green: '#3f7d45', lapis: '#3b5fb5', pink: '#c25599', red: '#c4503f', slategray: '#6a5b8f', tangerine: '#b8661c', turquoise: '#2a9aa6' },
    landcover: {
      grassland: 'rgba(226, 236, 202, 1)', barren: 'rgba(239, 231, 212, 1)', urban_area: 'rgba(232, 227, 216, 1)',
      farmland: 'rgba(237, 238, 212, 1)', glacier: 'rgba(255, 255, 255, 1)', scrub: 'rgba(223, 233, 199, 1)', forest: 'rgba(196, 219, 168, 1)',
    },
  };

  const CONTOUR = '#a2703f';
  let demSource = null, demKey = '';

  // Contour spacing in feet for each zoom: [minor, major].
  const THRESHOLDS = { 10: [200, 1000], 11: [100, 500], 12: [50, 250], 13: [40, 200], 14: [20, 100], 15: [10, 50] };

  function dem(terrain) {
    const key = terrain.maxzoom + '|' + location.origin;
    if (!demSource || demKey !== key) {
      demSource = new mlcontour.DemSource({
        url: location.origin + '/terrain-tiles/{z}/{x}/{y}',
        encoding: 'terrarium', maxzoom: terrain.maxzoom, minzoom: 0, sparse: true, worker: true, cacheSize: 200,
      });
      demSource.setupMaplibre(maplibregl);
      demKey = key;
    }
    return demSource;
  }

  // style() builds the whole MapLibre style. `terrain` is {maxzoom} when elevation is on the drive, else null.
  function style({ vectorUrl, origin, terrain }) {
    const layers = basemaps.layers('protomaps', FLAVOR, { lang: 'en' });
    // Trails and paths as brown dashes, like a paper topo map.
    for (const l of layers) {
      if (l.id === 'roads_other') { l.paint['line-dasharray'] = [3, 2]; l.paint['line-opacity'] = 0.75; l.paint['line-width'] = ['interpolate', ['linear'], ['zoom'], 13, 0.7, 18, 2]; }
      if (l.id === 'water_stream') { l.minzoom = 12; l.paint['line-width'] = 0.8; }
    }
    const sources = {
      protomaps: { type: 'vector', url: 'pmtiles://' + vectorUrl,
        attribution: '<a href="https://openstreetmap.org/copyright">© OpenStreetMap contributors</a>' },
    };
    if (terrain) {
      const d = dem(terrain);
      const elevation = '<a href="https://mapterhorn.com/attribution">© Mapterhorn</a>';
      sources.hills = { type: 'raster-dem', tiles: [d.sharedDemProtocolUrl], tileSize: 512, maxzoom: terrain.maxzoom, encoding: 'terrarium', attribution: elevation };
      sources.contours = { type: 'vector', maxzoom: 15, tiles: [d.contourProtocolUrl({
        multiplier: 3.28084, thresholds: THRESHOLDS, elevationKey: 'ele', levelKey: 'level', contourLayer: 'contours', overzoom: 1,
      })] };
      const hill = { id: 'hillshade', type: 'hillshade', source: 'hills', paint: {
        'hillshade-exaggeration': ['interpolate', ['linear'], ['zoom'], 5, 0.6, 12, 0.45, 15, 0.35],
        'hillshade-shadow-color': '#5c4a36', 'hillshade-highlight-color': 'rgba(255,255,255,0.6)',
        'hillshade-accent-color': '#7b6a52', 'hillshade-illumination-direction': 315 } };
      const lines = [
        { id: 'contours_minor', type: 'line', source: 'contours', 'source-layer': 'contours', minzoom: 10, filter: ['==', ['get', 'level'], 0],
          paint: { 'line-color': CONTOUR, 'line-opacity': 0.45, 'line-width': ['interpolate', ['linear'], ['zoom'], 10, 0.4, 15, 0.8] } },
        { id: 'contours_major', type: 'line', source: 'contours', 'source-layer': 'contours', minzoom: 10, filter: ['>', ['get', 'level'], 0],
          paint: { 'line-color': CONTOUR, 'line-opacity': 0.7, 'line-width': ['interpolate', ['linear'], ['zoom'], 10, 0.8, 15, 1.4] } },
      ];
      const label = { id: 'contours_label', type: 'symbol', source: 'contours', 'source-layer': 'contours', minzoom: 11,
        filter: ['>', ['get', 'level'], 0],
        layout: { 'symbol-placement': 'line', 'text-field': ['concat', ['number-format', ['get', 'ele'], {}], ' ft'],
          'text-font': ['Noto Sans Regular'], 'text-size': 10, 'symbol-spacing': 350, 'text-max-angle': 25 },
        paint: { 'text-color': '#86592f', 'text-halo-color': 'rgba(243,239,228,0.9)', 'text-halo-width': 1.4 } };
      const at = id => layers.findIndex(l => l.id === id);
      layers.splice(at('water'), 0, hill);              // shade the land, under water and roads
      layers.splice(at('roads_tunnels_other_casing'), 0, ...lines);
      layers.splice(at('address_label'), 0, label);
    }
    return {
      version: 8,
      glyphs: origin + '/maps-assets/fonts/{fontstack}/{range}.pbf',
      sprite: origin + '/maps-assets/sprites/v4/light',
      sources,
      layers,
    };
  }
  return { style, FLAVOR };
})();
