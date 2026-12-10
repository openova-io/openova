// The player of a recording (ACC-112): /replay/<session UID>, or with ?prefix=<prefix> for a recording kept
// longer than its session. It reads the manifest and a screen stream through the broker, which refuses a person
// who is not a reviewer of the recording, the person whose session it is, and a recording that does not verify.
// Its state line says only what it knows: "loading", "ready", "playing", "paused", "refused: <sentence>".
// It offers no download: the stream is played in the page and not kept.
(function () {
  'use strict';
  var $ = function (id) { return document.getElementById(id); };
  var m = /^\/replay\/([^/]+)$/.exec(location.pathname);
  var base = '/api/v1/recordings/' + (m ? m[1] : '');
  var rec = null;
  var loads = 0; // the number of the latest load

  function show(text) { $('state').textContent = text; }
  // refused stops the page; the stream choice stays open, so another stream of the recording can still be chosen.
  function refused(sentence) {
    if (rec) { rec.pause(); rec = null; }
    $('display').textContent = '';
    $('play').disabled = $('seek').disabled = true;
    $('stream').disabled = false;
    show('refused: ' + sentence);
  }
  function clock(ms) {
    var s = Math.floor(ms / 1000);
    return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
  }
  function at(position) {
    $('seek').value = String(position);
    $('time').textContent = clock(position) + ' / ' + clock(rec ? rec.getDuration() : 0);
  }

  // get reads a route of the broker; a refusal rejects with the broker's sentence.
  function get(path, as) {
    return fetch(path + location.search)
      .catch(function (e) { throw new Error('the broker could not be reached (' + e.message + ')'); })
      .then(function (r) {
        // a stream cut after its first byte rejects the read of its body: the page says so in its own sentence
        if (r.ok) return r[as]().catch(function () { throw new Error('the stream was cut before its end, so it is not played'); });
        return r.json().catch(function () { return {}; }).then(function (data) {
          throw new Error(data.message || 'the broker answered ' + r.status);
        });
      });
  }

  // load plays the stream name: the bytes arrive whole, then the library parses them. Each load has a number and
  // only the latest one touches the page: the answer of a load since replaced is dropped, never shown and never a
  // refusal of the stream that plays; and the stream choice is disabled until the load ends.
  function load(name) {
    var mine = ++loads;
    var current = function () { return mine === loads; };
    if (rec) { rec.abort(); rec.pause(); rec = null; } // the recording replaced stops being parsed
    $('display').textContent = '';
    $('play').textContent = 'Play';
    $('play').disabled = $('seek').disabled = $('stream').disabled = true;
    show('loading');
    get(base + '/streams/' + encodeURIComponent(name), 'blob').then(function (blob) {
      if (!current()) return;
      var r = new Guacamole.SessionRecording(blob);
      rec = r;
      $('display').appendChild(r.getDisplay().getElement());
      r.onload = function () {
        if (!current()) return;
        $('seek').max = String(r.getDuration());
        $('play').disabled = $('seek').disabled = $('stream').disabled = false;
        at(0);
        show('ready');
      };
      r.onerror = function (message) { if (current()) refused('the recording could not be played (' + message + ')'); };
      r.onplay = function () { if (current()) { $('play').textContent = 'Pause'; show('playing'); } };
      r.onpause = function () { if (current()) { $('play').textContent = 'Play'; show('paused'); } };
      r.onseek = function (position) { if (current()) at(position); };
    }).catch(function (e) { if (current()) refused(e.message); });
  }

  $('play').onclick = function () {
    if (!rec) return;
    if (rec.isPlaying()) rec.pause(); else rec.play();
  };
  $('seek').oninput = function () { if (rec) rec.seek(Number($('seek').value)); };
  $('stream').onchange = function () { load($('stream').value); };

  if (!m) { refused('the address names no recording; open /replay/<session UID>'); return; }
  get(base, 'json').then(function (manifest) {
    var screens = manifest.streams.filter(function (s) { return /^screen-/.test(s.name); });
    if (!screens.length) { refused('the recording has no screen stream'); return; }
    screens.forEach(function (s) {
      var o = document.createElement('option');
      o.value = o.textContent = s.name;
      $('stream').appendChild(o);
    });
    $('stream').hidden = screens.length < 2;
    load(screens[0].name);
  }).catch(function (e) { refused(e.message); });
})();
