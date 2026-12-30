// The player of a recording (ACC-112): /replay/<session UID>, or with ?prefix=<prefix> for a recording kept
// longer than its session. It reads the manifest and a screen stream through the broker, which refuses a person
// who is not a reviewer of the recording, the person whose session it is, and a recording that does not verify.
// Its state line says only what it knows: "loading", "ready", "playing", "paused", "refused: <sentence>".
// It offers no download: the stream is played in the page and not kept.
// With ?follow=true it observes a session still recording (ACC-230): it reads the stream route with follow=true,
// which answers the bytes stored so far and then each chunk as it is stored, and draws them as they arrive; the
// state line says "live", then "ended" when the recording takes no more chunks. It observes only: the page
// attaches no keyboard and no mouse, and its tunnel sends nothing, so a watcher's input reaches no target.
// ?stream=<name> names the screen stream to observe; when absent, screen-1, the screen of the session's first
// connection (the session agent numbers its connections from 1).
// ?t=<seconds> seeks the loaded recording to that moment on the recording's clock (ACC-204).
(function () {
  'use strict';
  var $ = function (id) { return document.getElementById(id); };
  var m = /^\/replay\/([^/]+)$/.exec(location.pathname);
  var base = '/api/v1/recordings/' + (m ? m[1] : '');
  var query = new URLSearchParams(location.search);
  var rec = null;
  var loads = 0; // the number of the latest load
  var watcher = null; // the client of the live mode

  function show(text) { $('state').textContent = text; }
  // refused stops the page; the stream choice stays open, so another stream of the recording can still be chosen.
  function refused(sentence) {
    if (rec) { rec.pause(); rec = null; }
    if (watcher) { watcher.disconnect(); watcher = null; }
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
        // ?t=<seconds> opens the recording at a moment on its own clock (ACC-204: the review page's finding).
        var t = Number(query.get('t'));
        if (t > 0) r.seek(Math.min(t * 1000, r.getDuration()));
      };
      r.onerror = function (message) { if (current()) refused('the recording could not be played (' + message + ')'); };
      r.onplay = function () { if (current()) { $('play').textContent = 'Pause'; show('playing'); } };
      r.onpause = function () { if (current()) { $('play').textContent = 'Play'; show('paused'); } };
      r.onseek = function (position) { if (current()) at(position); };
    }).catch(function (e) { if (current()) refused(e.message); });
  }

  // Follow is the tunnel of the live mode: it reads url and hands each instruction of the bytes to the client as
  // they arrive. It sends nothing; a refusal rejects with the broker's sentence.
  function Follow(url) {
    var tunnel = this, abort = null;
    this.sendMessage = function () {};
    this.connect = function () {
      var parser = new Guacamole.Parser(), utf8 = new Guacamole.UTF8Parser();
      parser.oninstruction = function (opcode, args) { if (tunnel.oninstruction) tunnel.oninstruction(opcode, args); };
      abort = new AbortController();
      tunnel.setState(Guacamole.Tunnel.State.CONNECTING);
      fetch(url, { credentials: 'same-origin', signal: abort.signal })
        .catch(function (e) { throw new Error('the broker could not be reached (' + e.message + ')'); })
        .then(function (r) {
          if (!r.ok) {
            return r.json().catch(function () { return {}; }).then(function (data) {
              throw new Error(data.message || 'the broker answered ' + r.status);
            });
          }
          tunnel.setState(Guacamole.Tunnel.State.OPEN);
          show('live');
          // every read, not only the first, says a cut in the page's own sentence
          var reader = r.body.getReader();
          var cut = function () { throw new Error('the observation was cut before the recording ended'); };
          return reader.read().then(function next(part) {
            if (part.done) return;
            parser.receive(utf8.decode(part.value));
            return reader.read().then(next, cut);
          }, cut);
        })
        .then(function () { if (watcher) { watcher = null; tunnel.disconnect(); show('ended'); } },
          function (e) { if (watcher) refused(e.message); });
    };
    this.disconnect = function () {
      if (abort) { abort.abort(); abort = null; }
      tunnel.setState(Guacamole.Tunnel.State.CLOSED);
    };
  }

  // observe draws the stream name of the session as its recording takes it.
  function observe(name) {
    $('play').hidden = $('seek').hidden = $('time').hidden = $('stream').hidden = true;
    show('loading');
    watcher = new Guacamole.Client(new Follow(base + '/streams/' + encodeURIComponent(name) + location.search));
    $('display').appendChild(watcher.getDisplay().getElement());
    watcher.connect();
  }

  $('play').onclick = function () {
    if (!rec) return;
    if (rec.isPlaying()) rec.pause(); else rec.play();
  };
  $('seek').oninput = function () { if (rec) rec.seek(Number($('seek').value)); };
  $('stream').onchange = function () { load($('stream').value); };

  if (!m) { refused('the address names no recording; open /replay/<session UID>'); return; }
  if (query.get('follow') === 'true') {
    Follow.prototype = new Guacamole.Tunnel();
    observe(query.get('stream') || 'screen-1');
    return;
  }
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
