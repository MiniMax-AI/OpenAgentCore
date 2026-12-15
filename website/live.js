// The paintings on this page are drawn by a shader. Each one is painted in when it first comes
// into view, then keeps moving: depth parallax, water, drifting clouds, light through the arches,
// a flight of birds, and ripples where the pointer touches the sea. A data image per painting
// (red = depth, green = water, blue = sky) tells the shader what is what. Without WebGL 2, or
// with reduced motion, the page keeps the plain images.
(() => {
  'use strict';
  const root = document.documentElement;
  if (!root.classList.contains('gl')) return;

  const VERT = `#version 300 es
in vec2 aPos; out vec2 vUv;
void main() { vUv = vec2(aPos.x * .5 + .5, .5 - aPos.y * .5); gl_Position = vec4(aPos, 0., 1.); }`;

  const NOISE = `
float hash(vec2 p) { p = fract(p * vec2(123.34, 456.21)); p += dot(p, p + 45.32); return fract(p.x * p.y); }
float vnoise(vec2 p) {
  vec2 i = floor(p), f = fract(p); f = f * f * (3. - 2. * f);
  return mix(mix(hash(i), hash(i + vec2(1, 0)), f.x), mix(hash(i + vec2(0, 1)), hash(i + vec2(1, 1)), f.x), f.y);
}
float fbm(vec2 p) { float a = .5, s = 0.; for (int i = 0; i < 4; i++) { s += a * vnoise(p); p = p * 2.03 + 17.; a *= .5; } return s; }`;

  const FRAG = `#version 300 es
precision highp float;
in vec2 vUv; out vec4 o;
uniform sampler2D uArt, uData, uRip;
uniform vec4 uMap;    // canvas uv -> uv of the whole painting
uniform vec4 uLoc;    // the part of the whole painting that the loaded image holds
uniform vec2 uPx, uRipTexel, uPar, uFocus;
uniform vec3 uSun;
uniform float uT, uReveal, uDolly, uFade, uAspect, uLod0, uRipOn;
uniform vec4 uBird[9];
uniform int uBirdN;
${NOISE}
vec3 art(vec2 g, float lod) { return textureLod(uArt, clamp((g - uLoc.xy) / uLoc.zw, 0., 1.), uLod0 + lod).rgb; }
float lum(vec3 c) { return dot(c, vec3(.3, .6, .1)); }

void main() {
  vec2 g = uMap.xy + vUv * uMap.zw;
  g = uFocus + (g - uFocus) / (1.015 + uDolly * .11);

  // Depth parallax: near things move more than far ones.
  vec2 par = uPar * vec2(.016, .011);
  g -= par * (texture(uData, g).r - .3);
  g -= par * (texture(uData, g).r - .3) * .35;
  vec3 D = texture(uData, g).rgb;
  float d = D.r, w = D.g, s = D.b;
  vec2 q = vec2(g.x * uAspect, g.y);

  // Painting in: an order in which paint reaches the canvas, in long diagonal strokes.
  float r = uReveal;
  float stroke = fbm(mat2(.88, -.48, .48, .88) * q * vec2(5., 30.));
  float order = .5 * fbm(q * 2.2 + 3.) + .3 * stroke + .2 * (g.x * .55 + (1. - g.y) * .45);
  float wash = smoothstep(0., .16, r * 1.8 - .42 - order);
  float soft = 5.5 * (1. - smoothstep(0., .5, r * 1.8 - .6 - order * .9));
  float live = smoothstep(.72, 1., r);

  // Water: small waves that get finer toward the horizon, and the ripples the pointer leaves.
  vec2 disp = vec2(0.);
  float glint = 0.;
  if (w > .01) {
    float near = .22 + d * 3.2;
    vec2 wq = vec2(q.x * .55, q.y * 2.3) * (44. / near);
    vec2 flow = vec2(uT * .32, -uT * .85);
    float n1 = vnoise(wq + flow), n2 = vnoise(wq * 1.9 - flow * 1.4 + 7.);
    disp = vec2(vnoise(wq + flow + vec2(.4, 0.)) - n1, vnoise(wq + flow + vec2(0., .4)) - n1) * .0042 * near;
    glint = pow(max(0., n1 * .62 + n2 * .62 - .56), 3.) * 9.;
    if (uRipOn > .5) {
      vec2 fb = vec2(vUv.x, 1. - vUv.y);
      float hx = texture(uRip, fb + vec2(uRipTexel.x, 0.)).r - texture(uRip, fb - vec2(uRipTexel.x, 0.)).r;
      float hy = texture(uRip, fb + vec2(0., uRipTexel.y)).r - texture(uRip, fb - vec2(0., uRipTexel.y)).r;
      disp += vec2(hx, -hy) * .028;
      glint += max(0., hx - hy) * 1.6;
    }
    disp *= w * live;
  }
  vec3 col = art(g + disp, soft);

  // Sky: clouds drift. Two copies of the flow, half a cycle apart, cross-fade so nothing ever snaps back.
  if (s > .01) {
    float cyc = uT * .021;
    vec2 dir = vec2(.034, 0.) + .008 * vec2(fbm(q * 3. + uT * .015) - .5, fbm(q * 3. + 9.) - .5);
    float p0 = fract(cyc), p1 = fract(cyc + .5), k = abs(1. - 2. * p0);
    vec2 g0 = g - dir * (p0 - .5), g1 = g - dir * (p1 - .5);
    vec3 moved = mix(art(g0, soft), art(g1, soft), k);
    col = mix(col, moved, s * mix(texture(uData, g0).b, texture(uData, g1).b, k) * live);
  }

  // Sun on the water, and surf that breathes.
  float sunPath = uSun.z * exp(-pow((g.x - uSun.x) * 5., 2.));
  col += vec3(1., .93, .8) * glint * w * (.05 + .6 * sunPath) * live;
  col *= 1. + w * smoothstep(.6, .8, lum(col)) * .1 * sin(uT * 1.1 + g.x * 37. + g.y * 11.) * live;

  // Light through the arches: march from each pixel toward the sun and count how much open sky is on the way.
  if (uSun.z > 0.) {
    vec2 to = uSun.xy - g;
    float fall = exp(-length(vec2(to.x * uAspect, to.y)) * 2.3);
    if (fall > .03) {
      float acc = 0., wgt = 1., j = hash(gl_FragCoord.xy);
      for (int i = 0; i < 12; i++) { acc += texture(uData, g + to * ((float(i) + j) / 12.) * .92).b * wgt; wgt *= .9; }
      float flick = .82 + .12 * sin(uT * .55) + .16 * vnoise(vec2(atan(to.y, to.x) * 16., uT * .22));
      col += vec3(1., .8, .55) * acc / 6.5 * fall * flick * .42 * uSun.z * live;
    }
  }

  // Birds: two curved strokes each, hidden behind anything near.
  for (int i = 0; i < uBirdN; i++) {
    vec4 b = uBird[i];
    vec2 p = vec2((g.x - b.x) * uAspect, g.y - b.y) / b.z;
    float ax = abs(p.x);
    if (ax < 1. && abs(p.y) < 1.) {
      float flap = sin(b.w);
      float wing = ax * (.12 + .6 * flap) - ax * ax * (.3 + .3 * flap);
      float th = .11 * (1. - ax * .8) + .025;
      float ink = smoothstep(th, th * .3, abs(p.y + wing));
      col = mix(col, vec3(.2, .16, .15), ink * .72 * (1. - smoothstep(.06, .2, d)) * live);
    }
  }

  // Underdrawing: the edges of the picture in sepia, there before the paint and covered by it.
  float a = wash, line = 0.;
  if (r < 1.) {
    vec2 e = uMap.zw * 1.3 / uPx;
    float gx = lum(art(g + vec2(e.x, 0.), 1.)) - lum(art(g - vec2(e.x, 0.), 1.));
    float gy = lum(art(g + vec2(0., e.y), 1.)) - lum(art(g - vec2(0., e.y), 1.));
    line = smoothstep(.05, .2, length(vec2(gx, gy))) * smoothstep(0., .22, r * 2.1 - order * .9) * (1. - wash) * .62;
    col *= 1. - .2 * wash * (1. - wash) * 4.;                         // the wet edge of a fresh stroke
  }
  col += (hash(gl_FragCoord.xy + 3.) - .5) * .014;
  vec3 rgb = col * a + vec3(.36, .27, .21) * line * (1. - a);
  float alpha = a + line * (1. - a);
  float fade = uFade > 0. ? smoothstep(0., uFade, vUv.y) : 1.;
  o = vec4(rgb, alpha) * fade;
}`;

  // The pointer's ripples: a wave equation on a small grid, with the shore as its boundary.
  const SIM = `#version 300 es
precision highp float;
out vec4 o;
uniform sampler2D uPrev, uData;
uniform vec2 uTexel;
uniform vec4 uDrop, uMap;
uniform float uAsp;
void main() {
  vec2 fb = gl_FragCoord.xy * uTexel;
  vec4 c = texture(uPrev, fb);
  float n = texture(uPrev, fb + vec2(uTexel.x, 0.)).r + texture(uPrev, fb - vec2(uTexel.x, 0.)).r
          + texture(uPrev, fb + vec2(0., uTexel.y)).r + texture(uPrev, fb - vec2(0., uTexel.y)).r;
  float h = (n * .5 - c.g) * .986;
  vec2 uv = vec2(fb.x, 1. - fb.y);
  vec2 dd = uv - uDrop.xy; dd.x *= uAsp;
  h += uDrop.w * exp(-dot(dd, dd) / (uDrop.z * uDrop.z));
  h *= smoothstep(.15, .6, texture(uData, uMap.xy + uv * uMap.zw).g);
  o = vec4(h, c.r, 0., 1.);
}`;

  const WHOLE = { coast: 6272 / 2688, plate: 2368 / 1760 };
  const scenes = [];
  let running = false, last = 0, scrollY = window.scrollY;

  function program(gl, vs, fs) {
    const p = gl.createProgram();
    for (const [type, src] of [[gl.VERTEX_SHADER, vs], [gl.FRAGMENT_SHADER, fs]]) {
      const sh = gl.createShader(type);
      gl.shaderSource(sh, src); gl.compileShader(sh);
      if (!gl.getShaderParameter(sh, gl.COMPILE_STATUS)) throw new Error(gl.getShaderInfoLog(sh));
      gl.attachShader(p, sh);
    }
    gl.bindAttribLocation(p, 0, 'aPos');
    gl.linkProgram(p);
    if (!gl.getProgramParameter(p, gl.LINK_STATUS)) throw new Error(gl.getProgramInfoLog(p));
    const u = {};
    for (let i = 0, n = gl.getProgramParameter(p, gl.ACTIVE_UNIFORMS); i < n; i++) {
      const name = gl.getActiveUniform(p, i).name.replace('[0]', '');
      u[name] = gl.getUniformLocation(p, name);
    }
    return { p, u };
  }

  function texture(gl, image, mips) {
    const t = gl.createTexture();
    gl.bindTexture(gl.TEXTURE_2D, t);
    gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA, gl.RGBA, gl.UNSIGNED_BYTE, image);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE);
    gl.texParameteri(gl.TEXTURE_2D, gl.TEXTURE_MIN_FILTER, mips ? gl.LINEAR_MIPMAP_LINEAR : gl.LINEAR);
    if (mips) gl.generateMipmap(gl.TEXTURE_2D);
    return t;
  }

  const load = (src) => new Promise((resolve, reject) => {
    const image = new Image();
    image.onload = () => resolve(image); image.onerror = reject; image.src = src;
  });
  const settled = (img) => img.complete && img.naturalWidth
    ? Promise.resolve() : new Promise((resolve, reject) => { img.addEventListener('load', resolve, { once: true }); img.addEventListener('error', reject, { once: true }); });

  class Scene {
    constructor(box) {
      this.box = box;
      this.img = box.querySelector('img');
      this.name = box.dataset.live;
      this.hero = this.name === 'coast';
      this.reveal = 0; this.started = 0; this.visible = false; this.scale = 1; this.slow = 0;
      this.par = [0, 0]; this.pointer = null; this.drop = null; this.t0 = performance.now() / 1000;
      this.birds = [];
    }

    still() {                                  // give the page back its plain image
      this.dead = true;
      if (this.canvas) this.canvas.remove();
      this.box.classList.remove('on'); this.box.classList.add('still');
    }

    async init() {
      await settled(this.img);
      const [art, data] = await Promise.all([load(this.img.currentSrc || this.img.src), load(`art/${this.name}-data.png`)]);
      const canvas = this.canvas = document.createElement('canvas');
      const gl = this.gl = canvas.getContext('webgl2', { alpha: true, premultipliedAlpha: true, antialias: false, powerPreference: 'high-performance' });
      if (!gl) throw new Error('no webgl2');
      canvas.addEventListener('webglcontextlost', () => this.still());
      this.main = program(gl, VERT, FRAG);
      gl.bindBuffer(gl.ARRAY_BUFFER, gl.createBuffer());
      gl.bufferData(gl.ARRAY_BUFFER, new Float32Array([-1, -1, 3, -1, -1, 3]), gl.STATIC_DRAW);
      gl.enableVertexAttribArray(0); gl.vertexAttribPointer(0, 2, gl.FLOAT, false, 0, 0);
      this.art = texture(gl, art, true); this.data = texture(gl, data, false);
      this.artSize = [art.naturalWidth, art.naturalHeight];
      // The phone layout loads only the right half of the coast.
      this.loc = /-tall-/.test(art.src) ? [.5, 0, .5, 1] : [0, 0, 1, 1];
      this.whole = this.hero ? WHOLE.coast : WHOLE.plate;
      if (gl.getExtension('EXT_color_buffer_float') || gl.getExtension('EXT_color_buffer_half_float')) this.sim = program(gl, VERT, SIM);
      if (this.hero) for (let i = 0; i < 7; i++) this.birds.push({ row: Math.ceil(i / 2), side: i % 2 ? 1 : -1, phase: Math.random() * 6.28, ox: 0, oy: 0 });
      this.box.append(canvas);
      this.resize();
      this.box.classList.add('on');
      const target = this.hero ? this.box.closest('.hero') : this.box;
      target.addEventListener('pointermove', (event) => this.move(event));
      target.addEventListener('pointerleave', () => { this.pointer = null; });
    }

    resize() {
      const rect = this.box.getBoundingClientRect();
      if (!rect.width || !this.gl) return;
      const gl = this.gl, dpr = Math.min(window.devicePixelRatio || 1, 2);
      const budget = Math.sqrt((this.hero ? 1.6e6 : 7e5) / (rect.width * rect.height * dpr * dpr));
      const k = dpr * Math.min(1, budget) * this.scale;
      const w = Math.max(2, Math.round(rect.width * k)), h = Math.max(2, Math.round(rect.height * k));
      if (w === this.canvas.width && h === this.canvas.height) return;
      this.canvas.width = w; this.canvas.height = h; this.css = [rect.width, rect.height];
      // object-fit: cover, done by hand: which part of the loaded image the box shows.
      const boxAspect = rect.width / rect.height, artAspect = this.artSize[0] / this.artSize[1];
      const fx = Math.min(1, boxAspect / artAspect), fy = Math.min(1, artAspect / boxAspect);
      const l = this.loc;
      this.map = [l[0] + (1 - fx) / 2 * l[2], l[1] + (1 - fy) / 2 * l[3], fx * l[2], fy * l[3]];
      this.lod0 = Math.max(0, Math.log2(this.artSize[0] * fx / w));
      if (this.sim) {
        const sw = this.hero ? 400 : 256, sh = Math.max(8, Math.round(sw / boxAspect));
        this.simSize = [sw, sh];
        for (const old of this.targets || []) { gl.deleteTexture(old.tex); gl.deleteFramebuffer(old.fbo); }
        this.targets = [0, 1].map(() => {
          const tex = gl.createTexture();
          gl.bindTexture(gl.TEXTURE_2D, tex);
          gl.texImage2D(gl.TEXTURE_2D, 0, gl.RGBA16F, sw, sh, 0, gl.RGBA, gl.HALF_FLOAT, null);
          for (const [key, value] of [[gl.TEXTURE_MIN_FILTER, gl.LINEAR], [gl.TEXTURE_MAG_FILTER, gl.LINEAR], [gl.TEXTURE_WRAP_S, gl.CLAMP_TO_EDGE], [gl.TEXTURE_WRAP_T, gl.CLAMP_TO_EDGE]]) gl.texParameteri(gl.TEXTURE_2D, key, value);
          const fbo = gl.createFramebuffer();
          gl.bindFramebuffer(gl.FRAMEBUFFER, fbo);
          gl.framebufferTexture2D(gl.FRAMEBUFFER, gl.COLOR_ATTACHMENT0, gl.TEXTURE_2D, tex, 0);
          gl.clearColor(0, 0, 0, 1); gl.clear(gl.COLOR_BUFFER_BIT);
          return { tex, fbo };
        });
        if (gl.checkFramebufferStatus(gl.FRAMEBUFFER) !== gl.FRAMEBUFFER_COMPLETE) this.sim = null;
        gl.bindFramebuffer(gl.FRAMEBUFFER, null);
      }
    }

    move(event) {
      const rect = this.canvas.getBoundingClientRect();
      const x = (event.clientX - rect.left) / rect.width, y = (event.clientY - rect.top) / rect.height;
      const before = this.pointer;
      this.pointer = [x, y];
      if (x < 0 || x > 1 || y < 0 || y > 1) return;
      const speed = before ? Math.hypot(x - before[0], y - before[1]) : .01;
      this.drop = [x, y, this.hero ? .012 : .02, Math.min(.3, .05 + speed * 7)];
    }

    flock(t, dt) {                              // a V of gulls that crosses the sky and scatters from the pointer
      const span = 46, u = (t % span) / span;
      const lx = -.12 + 1.3 * u, ly = .2 + .05 * Math.sin(t * .21) + .03 * Math.sin(t * .53 + 1.);
      const out = new Float32Array(36);
      this.birds.forEach((bird, i) => {
        let x = lx - bird.row * .017 / this.whole * 2.2, y = ly + bird.side * bird.row * .013 + .004 * Math.sin(t * .9 + i);
        if (this.pointer) {
          const px = this.map[0] + this.pointer[0] * this.map[2], py = this.map[1] + this.pointer[1] * this.map[3];
          const dx = (x + bird.ox - px) * this.whole, dy = y + bird.oy - py, dist = Math.hypot(dx, dy) + 1e-4;
          if (dist < .09) { const push = (.09 - dist) * 1.6 * dt; bird.ox += dx / dist * push / this.whole; bird.oy += dy / dist * push; }
        }
        bird.ox *= 1 - Math.min(1, dt * .9); bird.oy *= 1 - Math.min(1, dt * .9);
        const glide = .5 + .5 * Math.sin(t * .37 + i * 1.7);
        bird.phase += dt * (7.5 + 5 * Math.hypot(bird.ox, bird.oy) * 40) * (glide > .82 ? .12 : 1);
        out.set([x + bird.ox, y + bird.oy, .0105 * (1 - bird.row * .06), bird.phase], i * 4);
      });
      return out;
    }

    frame(now, dt) {
      const gl = this.gl, t = now - this.t0;
      if (this.started && this.reveal < 1) {
        const x = Math.min(1, (now - this.started) / (this.hero ? 3.6 : 2.6));
        this.reveal = x < .5 ? 2 * x * x : 1 - Math.pow(-2 * x + 2, 2) / 2;
      }
      // With no pointer the view sways a little by itself.
      const aim = this.pointer ? [this.pointer[0] * 2 - 1, this.pointer[1] * 2 - 1] : [.45 * Math.sin(t * .23), .35 * Math.cos(t * .17)];
      const ease = 1 - Math.exp(-dt * 3.5);
      this.par[0] += (aim[0] - this.par[0]) * ease; this.par[1] += (aim[1] - this.par[1]) * ease;

      if (this.sim) {
        const [a, b] = this.targets, s = this.sim;
        gl.useProgram(s.p);
        gl.bindFramebuffer(gl.FRAMEBUFFER, b.fbo);
        gl.viewport(0, 0, this.simSize[0], this.simSize[1]);
        gl.activeTexture(gl.TEXTURE0); gl.bindTexture(gl.TEXTURE_2D, a.tex); gl.uniform1i(s.u.uPrev, 0);
        gl.activeTexture(gl.TEXTURE1); gl.bindTexture(gl.TEXTURE_2D, this.data); gl.uniform1i(s.u.uData, 1);
        gl.uniform2f(s.u.uTexel, 1 / this.simSize[0], 1 / this.simSize[1]);
        gl.uniform4fv(s.u.uMap, this.map);
        gl.uniform1f(s.u.uAsp, this.css[0] / this.css[1]);
        gl.uniform4fv(s.u.uDrop, this.drop || [0, 0, 1, 0]);
        this.drop = null;
        gl.drawArrays(gl.TRIANGLES, 0, 3);
        this.targets.reverse();
      }

      const m = this.main;
      gl.useProgram(m.p);
      gl.bindFramebuffer(gl.FRAMEBUFFER, null);
      gl.viewport(0, 0, this.canvas.width, this.canvas.height);
      gl.activeTexture(gl.TEXTURE0); gl.bindTexture(gl.TEXTURE_2D, this.art); gl.uniform1i(m.u.uArt, 0);
      gl.activeTexture(gl.TEXTURE1); gl.bindTexture(gl.TEXTURE_2D, this.data); gl.uniform1i(m.u.uData, 1);
      gl.activeTexture(gl.TEXTURE2); gl.bindTexture(gl.TEXTURE_2D, this.sim ? this.targets[0].tex : this.data); gl.uniform1i(m.u.uRip, 2);
      gl.uniform4fv(m.u.uMap, this.map); gl.uniform4fv(m.u.uLoc, this.loc);
      gl.uniform2f(m.u.uPx, this.canvas.width, this.canvas.height);
      gl.uniform2f(m.u.uRipTexel, this.sim ? 1 / this.simSize[0] : 0, this.sim ? 1 / this.simSize[1] : 0);
      gl.uniform2fv(m.u.uPar, this.par);
      gl.uniform1f(m.u.uT, t); gl.uniform1f(m.u.uReveal, this.reveal);
      gl.uniform1f(m.u.uAspect, this.whole); gl.uniform1f(m.u.uLod0, this.lod0);
      gl.uniform1f(m.u.uRipOn, this.sim ? 1 : 0);
      if (this.hero) {
        const top = this.box.closest('.hero').offsetHeight;
        gl.uniform1f(m.u.uDolly, Math.min(1, scrollY / top));
        gl.uniform2f(m.u.uFocus, .775, .3); gl.uniform3f(m.u.uSun, .775, .295, 1);
        gl.uniform1f(m.u.uFade, this.loc[0] ? .3 : .34);
        gl.uniform4fv(m.u.uBird, this.flock(t, dt)); gl.uniform1i(m.u.uBirdN, this.birds.length);
      } else {
        gl.uniform1f(m.u.uDolly, this.pointer ? .3 : 0);
        gl.uniform2f(m.u.uFocus, .5, .5); gl.uniform3f(m.u.uSun, 0, 0, 0);
        gl.uniform1f(m.u.uFade, 0); gl.uniform1i(m.u.uBirdN, 0);
      }
      gl.drawArrays(gl.TRIANGLES, 0, 3);

      // A machine that cannot keep up gets a smaller canvas, and in the end the plain image.
      this.slow = dt > .034 ? this.slow + 1 : Math.max(0, this.slow - 2);
      if (this.slow > 45) {
        this.slow = 0;
        if (this.scale > .5) { this.scale *= .75; this.resize(); } else if (this.reveal >= 1) this.still();
      }
    }
  }

  function tick(ms) {
    const now = ms / 1000, dt = Math.min(.1, now - last || .016);
    last = now;
    let any = false;
    for (const scene of scenes) if (scene.visible && !scene.dead && scene.gl) { scene.frame(now, dt); any = true; }
    running = any && !document.hidden;
    if (running) requestAnimationFrame(tick);
  }
  const wake = () => { if (!running && !document.hidden) { running = true; last = 0; requestAnimationFrame(tick); } };

  const seen = new IntersectionObserver((entries) => {
    for (const entry of entries) {
      const scene = scenes.find((s) => s.box === entry.target);
      scene.visible = entry.isIntersecting;
      if (entry.isIntersecting && !scene.started && (scene.hero || entry.intersectionRatio > .3)) scene.started = performance.now() / 1000;
    }
    wake();
  }, { threshold: [0, .3, .6] });

  for (const box of document.querySelectorAll('[data-live]')) {
    const scene = new Scene(box);
    scenes.push(scene);
    scene.init().then(() => { seen.observe(box); }, () => scene.still());
  }
  addEventListener('scroll', () => { scrollY = window.scrollY; }, { passive: true });
  addEventListener('resize', () => { for (const scene of scenes) if (!scene.dead) scene.resize(); wake(); });
  document.addEventListener('visibilitychange', wake);
})();
