/* Songbird route drawing: live traffic and the sample-task demo.
   The page is complete without this file. If anything here fails, the static drawing stands. */
(function () {
  try {
    var d = document, fig = d.querySelector('.chart'), st = d.getElementById('status'),
      items = d.querySelectorAll('.tasks li[data-route]');
    if (!fig || !st || !items.length || !window.requestAnimationFrame) return;

    var NS = 'http://www.w3.org/2000/svg', def = st.textContent,
      still = matchMedia('(prefers-reduced-motion: reduce)'),
      cur = null,      // the pressed sample-task button, if any
      live = null,     // the drawing (wide or tall) the dots are in
      dots = [],       // tasks in flight
      raf = 0, nextAt = 0, paused = false, seen = true;

    function visible() {
      var s = fig.querySelectorAll('svg');
      for (var i = 0; i < s.length; i++) if (s[i].getBoundingClientRect().width) return s[i];
    }
    function each(sel, fn) { var n = fig.querySelectorAll(sel); for (var i = 0; i < n.length; i++) fn(n[i]); }
    function gone(el) { if (el.parentNode) el.parentNode.removeChild(el); }
    function ease(k) { return k * k * (3 - 2 * k); }

    // A task is a dot. It leaves its repo in ink and takes its destination colour as it passes Songbird.
    function launch(path, svg, dur, big, done) {
      var el = d.createElementNS(NS, 'circle'), p = path.getPointAtLength(0), wide = svg.viewBox.baseVal.width > 600;
      el.setAttribute('class', 'flow');
      el.setAttribute('r', (wide ? 5 : 4) + (big ? 1.5 : 0));
      el.setAttribute('cx', p.x);
      el.setAttribute('cy', p.y);
      svg.appendChild(el);
      dots.push({ el: el, path: path, svg: svg, len: path.getTotalLength(), dur: dur, t0: 0, done: done,
        to: path.classList.contains('open') ? 'open' : 'frontier',
        wx: svg.getAttribute('data-wx'), wy: svg.getAttribute('data-wy') });
    }
    function land(o) {
      var n = o.svg.querySelector('[data-n="' + o.path.getAttribute('data-hit') + '"]');
      if (n) { n.classList.add('hit'); setTimeout(function () { n.classList.remove('hit'); }, 180); }
      gone(o.el);
      if (o.done) o.done();
    }
    function drop() { for (var i = 0; i < dots.length; i++) gone(dots[i].el); dots = []; }

    function running() { return dots.length > 0 || (!still.matches && !cur && !paused && seen); }
    function kick() { if (!raf && running()) raf = requestAnimationFrame(frame); }

    function frame(t) {
      raf = 0;
      try {
        var svg = visible(), i;
        if (svg !== live) { if (cur) reset(); else drop(); live = svg; }
        // Background traffic, only while no sample task is selected.
        if (svg && !cur && !paused && seen && !still.matches && t >= nextAt && dots.length < 5) {
          var all = svg.querySelectorAll('.route'), free = [];
          for (i = 0; i < all.length; i++) {
            var taken = false;
            for (var j = 0; j < dots.length; j++) if (dots[j].path === all[i]) taken = true;
            if (!taken) free.push(all[i]);
          }
          if (free.length) launch(free[Math.floor(Math.random() * free.length)], svg, 2600 + Math.random() * 900);
          nextAt = t + 450 + Math.random() * 650;
        }
        for (i = dots.length - 1; i >= 0; i--) {
          var o = dots[i];
          if (!o.t0) o.t0 = t;
          var k = Math.min((t - o.t0) / o.dur, 1), p = o.path.getPointAtLength(ease(k) * o.len);
          o.el.setAttribute('cx', p.x);
          o.el.setAttribute('cy', p.y);
          if (!o.dec && (o.wx ? p.x >= +o.wx : p.y >= +o.wy)) { o.dec = 1; o.el.setAttribute('class', 'flow ' + o.to); }
          if (k === 1) { dots.splice(i, 1); land(o); }
        }
      } catch (err) { drop(); }
      kick();
    }

    function clear() {
      drop();
      each('.route.on', function (n) { n.classList.remove('on'); });
      fig.classList.remove('picking');
      if (cur) cur.setAttribute('aria-pressed', 'false');
      cur = null;
    }
    function reset() { clear(); st.textContent = def; nextAt = 0; kick(); }

    function send(btn, li) {
      clear();
      cur = btn;
      btn.setAttribute('aria-pressed', 'true');
      var id = li.getAttribute('data-route'), msg = li.getAttribute('data-status');
      fig.classList.add('picking');
      each('.route[data-route="' + id + '"]', function (n) { n.classList.add('on'); });
      var svg = visible(), path = svg && svg.querySelector('.route[data-route="' + id + '"]');
      if (!path || still.matches || !path.getTotalLength) { st.textContent = msg; return; }
      st.textContent = 'Routing…';
      live = svg;
      launch(path, svg, 1400, true, function () { if (cur === btn) st.textContent = msg; });
      kick();
    }

    for (var i = 0; i < items.length; i++) (function (li) {
      var b = d.createElement('button');
      b.type = 'button';
      b.setAttribute('aria-pressed', 'false');
      while (li.firstChild) b.appendChild(li.firstChild);
      li.appendChild(b);
      b.addEventListener('click', function () { if (cur === b) reset(); else send(b, li); });
    })(items[i]);

    d.addEventListener('keydown', function (e) { if (cur && (e.key === 'Escape' || e.key === 'Esc')) reset(); });

    // Looping motion gets a pause control. With "reduce motion" on there is no loop, so no control.
    var cap = fig.querySelector('figcaption');
    if (cap && !still.matches) {
      var pb = d.createElement('button');
      pb.type = 'button';
      pb.className = 'pause';
      pb.textContent = 'Pause animation';
      pb.addEventListener('click', function () {
        paused = !paused;
        pb.textContent = paused ? 'Play animation' : 'Pause animation';
        if (paused && !cur) drop();
        kick();
      });
      cap.appendChild(pb);
    }

    // No traffic while the drawing is off screen.
    if (window.IntersectionObserver) {
      new IntersectionObserver(function (e) { seen = e[e.length - 1].isIntersecting; kick(); }).observe(fig);
    }

    d.documentElement.classList.add('js');
    live = visible();
    nextAt = performance.now() + 1700; // let the routes finish drawing first
    kick();
  } catch (err) { /* static page still stands */ }
})();
