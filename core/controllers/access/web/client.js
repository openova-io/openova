// The client page of an access session (ACC-107): /connect?namespace=<ns>&grant=<grant>, or
// &target=<target>&breakGlass=1. Its state line says only what it knows: "connecting" until
// guacd's first frame, "connected", "ended: <reason>", "refused: <sentence>"; a lost tunnel hides the screen.
(function () {
  'use strict';
  var $ = function (id) { return document.getElementById(id); };
  var q = new URLSearchParams(location.search);
  var ns = q.get('namespace') || '', grant = q.get('grant') || '', target = q.get('target') || '';
  var breakGlass = q.get('breakGlass') === '1' && !grant;
  var client = null, stream = null, over = false, active = false, retry = null, notAfter = 0;

  function show(text) { $('state').textContent = text; }
  function stop() {
    over = true;
    clearTimeout(retry);
    if (stream) stream.close();
    if (client) { var c = client; client = null; c.disconnect(); }
    $('display').hidden = $('end').hidden = $('notice').hidden = true;
    $('left').textContent = '';
  }
  function refused(sentence) { if (!over) { stop(); show('refused: ' + sentence); } }
  function ended(reason) { if (!over) { stop(); show('ended: ' + (reason || 'no reason given')); } }

  // api calls a route of the broker; a refusal rejects with the broker's sentence.
  // A target of another region (ACC-250) is opened by that region's broker: the
  // page goes to the address the broker names, and this call never settles.
  function api(path, body) {
    return fetch(path, {method: 'POST', body: body ? JSON.stringify(body) : undefined, headers: {'Content-Type': 'application/json', 'X-Access-Notice-Accepted': 'true'}})
      .catch(function (e) { throw new Error('the broker could not be reached (' + e.message + ')'); })
      .then(function (r) {
        return r.json().catch(function () { return {}; }).then(function (data) {
          if (r.ok) return data;
          if (data.error === 'other-region' && /^https:\/\/[^/]+\/connect\?/.test(data.location || '')) {
            show('opening in the region of the target');
            location.replace(data.location);
            return new Promise(function () {});
          }
          throw new Error(data.message || 'the broker answered ' + r.status);
        });
      });
  }

  function tick() {
    if (over) return;
    var s = Math.max(0, Math.floor((notAfter - Date.now()) / 1000));
    $('left').textContent = 'time left ' + Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
    setTimeout(tick, 1000);
  }

  // follow reads the session's phases; the stream ends every minute and the
  // browser opens it again through the sign-on gate.
  function follow(session) {
    var base = '/api/v1/sessions/' + encodeURIComponent(session.namespace) + '/' + encodeURIComponent(session.name);
    notAfter = Date.parse(session.notAfter);
    $('end').hidden = false;
    $('end').onclick = function () { api(base + '/end').catch(function (e) { refused(e.message); }); };
    tick();
    listen(base);
  }

  // listen opens the event stream; a refused reopen is tried once as a fresh request, which the gate passes
  // with its refreshed token, and a 401 or the gate's redirect to the sign-in then ends the page, signed out.
  function listen(base) {
    var lost = 'the state of the session can no longer be read, so this screen is not live; open the page again';
    stream = new EventSource(base + '/events');
    stream.addEventListener('phase', function (e) {
      var p = JSON.parse(e.data);
      if (p.phase === 'Active' && !active) { active = true; connect(base); }
      else if (/^(Closing|Closed|Failed)$/.test(p.phase)) ended(p.endReason);
    });
    stream.onerror = function () {
      if (over || stream.readyState !== EventSource.CLOSED) return;
      var ac = new AbortController();
      fetch(base + '/events', {signal: ac.signal, redirect: 'manual'}).then(function (r) {
        ac.abort();
        if (r.ok) listen(base);
        else if (r.status === 401 || r.type === 'opaqueredirect') ended('signed out');
        else refused(lost);
      }, function () { refused(lost); });
    };
  }

  function fit() {
    var d = client && client.getDisplay(), el = $('display');
    if (!d || !d.getWidth()) return;
    d.scale(Math.min(el.clientWidth / d.getWidth(), el.clientHeight / d.getHeight()));
  }

  // connect opens one tunnel; when it is lost (the library leaves that to the
  // page) the screen is hidden and the next is opened while the session is Active.
  function connect(base) {
    if (over) return;
    var el = $('display');
    var tunnel = new Guacamole.WebSocketTunnel(base + '/tunnel');
    var c = client = new Guacamole.Client(tunnel);
    var display = c.getDisplay();
    el.replaceChildren(display.getElement());
    display.onresize = fit;
    new Guacamole.Mouse(display.getElement()).onEach(['mousedown', 'mousemove', 'mouseup'], function (e) { c.sendMouseState(e.state, true); });
    function lost() {
      if (over || c !== client) return;
      client = null;
      el.hidden = true;
      show('connecting');
      c.disconnect();
      retry = setTimeout(function () { connect(base); }, 2000);
    }
    tunnel.onerror = function (status) {
      if (status.code === 769) refused('your sign-in has ended; open the page again to sign in');
    };
    tunnel.onstatechange = function (state) { if (state === Guacamole.Tunnel.State.CLOSED) lost(); };
    c.onstatechange = function (state) {
      if (over || c !== client) return;
      if (state === Guacamole.Client.State.DISCONNECTED) lost();
      else if (state === Guacamole.Client.State.CONNECTED) { el.hidden = false; show('connected'); fit(); }
    };
    show('connecting');
    c.connect('width=' + Math.max(1, el.clientWidth || innerWidth) + '&height=' + Math.max(1, el.clientHeight || innerHeight - 40) +
      '&dpi=96&timezone=' + encodeURIComponent(Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'));
  }

  function start() {
    if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(ns) || !(grant || (breakGlass && target))) {
      refused('the address names no namespace and grant');
      return;
    }
    var keyboard = new Guacamole.Keyboard(document);
    keyboard.onkeydown = function (k) { if (client) client.sendKeyEvent(1, k); return !client; };
    keyboard.onkeyup = function (k) { if (client) client.sendKeyEvent(0, k); };
    window.addEventListener('resize', fit);
    $('reason-box').hidden = !breakGlass;
    $('notice').hidden = false;
    show('not connected');
    $('accept').onclick = function () {
      $('notice').hidden = true;
      show('connecting');
      var body = breakGlass ? {namespace: ns, target: target, breakGlassReason: $('reason').value} : {namespace: ns, grant: grant};
      api('/api/v1/sessions', body).then(follow, function (e) { refused(e.message); });
    };
  }

  if (typeof Guacamole === 'undefined') refused('the session library did not load');
  else start();
})();
