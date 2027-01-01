const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const { join } = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const html = readFileSync(join(__dirname, '../web/index.html'), 'utf8');
const script = html.split('<script>')[1].split('</script>')[0];
const noop = () => {};

// Run the embedded player with local media responses and no browser or network.
function player() {
  const element = () => Object.assign(new EventTarget(), {
    style: {}, classList: { add: noop, remove: noop, toggle: noop },
    showModal() { this.open = true; }, close() { this.open = false; },
    appendChild: noop, removeAttribute: noop,
  });
  const elements = new Map();
  function select(key) {
    if (key === '#nav' || key === '#chips') return null;
    if (!elements.has(key)) elements.set(key, element());
    return elements.get(key);
  }
  const tracks = new Set();
  const video = Object.assign(select('#video'), {
    duration: 100, currentTime: 0, play: async () => {}, pause() { this.paused = true; }, load: noop,
    querySelectorAll: () => tracks,
    appendChild(track) { tracks.add(track); track.remove = () => tracks.delete(track); },
  });
  const context = {
    document: Object.assign(element(), { documentElement: element(), querySelector: select,
      getElementById: id => select('#'+id), querySelectorAll: () => [], createElement: element }),
    window: element(), navigator: {}, history: { pushState: noop }, location: { hash: '' },
    localStorage: { getItem: key => key === 'nuitelle.playMode' ? 'direct' : null },
    IntersectionObserver: class {}, MutationObserver: class { observe() {} },
    setInterval: noop, clearInterval: noop, setTimeout: noop, clearTimeout: noop,
    fetch: async url => {
      const match = url.match(/^\/api\/media\/(\w+)(\/subtitles)?$/);
      if (!match) return new Promise(noop);
      const id = match[1];
      const data = match[2] ? { items: id === 'a' ? [{url: 'a.vtt'}] : [] } : {item: {id}};
      return { ok: true, json: () => data };
    },
  };
  const state = vm.runInNewContext(script + '\nstate', context);
  return { ...context, select, video, tracks, state };
}

test('one swipe seeks once after switching clips', async () => {
  const { openPlayer, video } = player();
  await openPlayer('a');
  await openPlayer('b');
  video.dispatchEvent(Object.assign(new Event('touchstart'), { touches: [{clientX: 0, clientY: 0}] }));
  video.dispatchEvent(Object.assign(new Event('touchend'), { changedTouches: [{clientX: 80, clientY: 0}] }));
  assert.equal(video.currentTime, 10);
});

test('switching to a clip without subtitles removes old tracks and controls', async () => {
  const { openPlayer, loadSubs, tracks, select } = player();
  await openPlayer('a');
  await loadSubs('a');
  assert.equal(tracks.size, 1);
  await openPlayer('b');
  await loadSubs('b');
  assert.equal(tracks.size, 0);
  assert.equal(select('#subOff').style.display, 'none');
  await loadSubs('a');
  assert.equal(tracks.size, 0);
});

test('back navigation stops playback', async () => {
  const { openPlayer, window, video } = player();
  await openPlayer('a');
  window.dispatchEvent(new Event('popstate'));
  assert.equal(video.paused, true);
});

test('a previous A-B loop does not seek the next clip', async () => {
  const { openPlayer, select, video, state } = player();
  await openPlayer('a');
  video.currentTime = 10;
  select('#abBtn').onclick();
  video.currentTime = 20;
  select('#abBtn').onclick();
  assert.equal(state.abB, 20);
  await openPlayer('b');
  assert.equal(state.abA, null);
  assert.equal(state.abB, null);
});
