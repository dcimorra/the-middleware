// The site's resources on its page, as three bars read at a glance: how
// much memory it may hold, how many cores it may take, and how it ranks
// against the other sites when they compete. The scale of each bar is the
// machine (GET /sites/{d}/limits), its far right means "no limit", and
// what the site uses now is said under it, so a ceiling is never set
// blind. Saving writes the manifest's `limits` (the owner's alone: a
// delegate cannot raise what its site takes from the machine), applied
// live by the house.
//
// A docker container lives in the daemon's cgroup, not in the site's: it
// takes its limits through docker's own flags. A docker run is the site,
// so it takes the block's own fields; each docker service's container has
// bars of its own (limits.services.<name>), since a database and the
// processes beside it need two numbers, not one budget either would fit.
// Until the card is saved for a container, docker.* holds it, and its
// bars start from those numbers.
//
// The bars move in steps rather than bytes: "1.5 GB" is a decision, and
// 1 563 914 240 is a slip of the thumb.

import { h, clear, fmtBytes } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { notice } from "../components/page.js";
import { toast, toastError } from "../components/toast.js";

const MiB = 1 << 20;
const GiB = 1 << 30;
const MEMORY_STEPS = [128, 256, 384, 512, 768, 1024, 1536, 2048, 3072, 4096, 6144, 8192, 12288, 16384, 24576, 32768, 49152, 65536, 98304, 131072].map((m) => m * MiB);
const CPU_STEPS = [0.25, 0.5, 0.75, 1, 1.5, 2, 3, 4, 6, 8, 12, 16, 24, 32, 48, 64];
// cpu_weight on the cgroup scale, 100 an equal share with every site.
const WEIGHTS = [25, 50, 100, 200, 400];

// parseSize reads a size as the manifest writes it ("512m", "1.5g").
export function parseSize(s) {
  if (s === undefined || s === null || s === "") return 0;
  const m = String(s).trim().toLowerCase().match(/^(\d+(?:\.\d+)?)\s*([kmgt]?)i?b?$/);
  if (!m) return 0;
  const mult = { "": 1, k: 1024, m: MiB, g: GiB, t: 1024 * GiB }[m[2]];
  return Math.round(Number(m[1]) * mult);
}

// sizeText writes bytes back the way an operator would: whole gigabytes
// as "2g", the rest in megabytes.
export function sizeText(n) {
  return n % GiB === 0 ? `${n / GiB}g` : `${Math.round(n / MiB)}m`;
}

// nearest is the index of the step closest to v, for a limit written by
// hand that is not on the bar's steps.
function nearest(steps, v) {
  let best = 0;
  for (let i = 1; i < steps.length; i++) if (Math.abs(steps[i] - v) < Math.abs(steps[best] - v)) best = i;
  return best;
}

export function resourcesCard(domain) {
  const el = h("section", { class: "card site-section site-res" });
  const path = `/sites/${enc(domain)}/limits`;
  let data = null;
  let last = null; // the last CPU reading: {usec, at}
  let cpuNow = null; // cores in use, between the last two readings
  let dirty = false;
  // Polled while it is on the page, as the cluster card is: the overview
  // rebuilds around it and takes it away when the site's page closes.
  let seen = false;
  let memSteps = [], cpuSteps = [];
  // A group is one set of bars: the site's own (service null) or one
  // docker service's container. Its sliders are indices into the steps,
  // the last index of the memory and CPU bars being "no limit"; from is
  // the block it was drawn from and start the indices it began at, so a
  // bar left alone writes back what was written (a hand-written 700m
  // stays 700m instead of jumping to the nearest step and restarting a
  // container for nothing).
  let site = null;
  let containers = [];

  function group(service, from) {
    const g = { service, from: from || {} };
    const mem = parseSize(g.from.memory);
    g.mem = mem ? nearest(memSteps, mem) : memSteps.length;
    g.cpu = g.from.cpus ? nearest(cpuSteps, g.from.cpus) : cpuSteps.length;
    g.w = nearest(WEIGHTS, g.from.cpu_weight || 100);
    g.start = { mem: g.mem, cpu: g.cpu, w: g.w };
    return g;
  }

  // fromDocker is a container's docker.* as a block on the cgroup's
  // scale: what holds it until the card is saved for it.
  function fromDocker(d) {
    const out = {};
    if (d.memory) out.memory = d.memory;
    if (d.cpus) out.cpus = d.cpus;
    if (d.cpu_weight) out.cpu_weight = Math.max(1, Math.round(d.cpu_weight * 100 / 1024));
    if (d.pids) out.pids = d.pids;
    return out;
  }

  const pieces = () => (data && data.docker) || [];
  const runPiece = () => pieces().find((d) => !d.service);
  // ruled says whether the block already speaks for a container.
  const ruled = (d) => !!(data && data.limits && (d.service ? (data.limits.services || {})[d.service] : true));

  function groups() {
    const run = runPiece();
    site = group(null, run && !ruled(run) ? fromDocker(run) : data.limits);
    containers = pieces().filter((d) => d.service).map((d) =>
      group(d.service, ruled(d) ? data.limits.services[d.service] : fromDocker(d)));
  }

  // fields are a group's bars as a block's memory, cpus and cpu_weight.
  function fields(g) {
    const out = {};
    if (g.mem === g.start.mem && g.from.memory) out.memory = g.from.memory;
    else if (g.mem < memSteps.length) out.memory = sizeText(memSteps[g.mem]);
    if (g.cpu === g.start.cpu && g.from.cpus) out.cpus = g.from.cpus;
    else if (g.cpu < cpuSteps.length) out.cpus = cpuSteps[g.cpu];
    if (g.w === g.start.w && g.from.cpu_weight) out.cpu_weight = g.from.cpu_weight;
    else if (WEIGHTS[g.w] !== 100) out.cpu_weight = WEIGHTS[g.w];
    return out;
  }

  // The limits as the bars say them, over what the manifest has: the
  // fields this card does not draw (memory_high, pids, network) are kept,
  // and a squeeze point left above a lowered ceiling goes, or the save
  // fails. Every container gets its entry, so from this save on the page
  // is what holds each one. {} rather than no block: "no limits" said
  // here is a decision, and on a docker run it is the one that takes
  // over from docker.*.
  function toLimits() {
    const out = { ...((data && data.limits) || {}) };
    delete out.memory; delete out.cpus; delete out.cpu_weight;
    const run = runPiece();
    if (run && !ruled(run) && run.pids && !out.pids) out.pids = run.pids;
    Object.assign(out, fields(site));
    if (out.memory_high && out.memory && parseSize(out.memory_high) > parseSize(out.memory)) delete out.memory_high;
    const services = { ...(out.services || {}) };
    for (const g of containers) {
      const entry = fields(g);
      if (g.from.pids) entry.pids = g.from.pids;
      services[g.service] = entry;
    }
    if (Object.keys(services).length) out.services = services; else delete out.services;
    return out;
  }

  // where is the position on a bar of a value between its steps (log
  // between two neighbours, as the steps grow): the mark of what the site
  // uses now, so the thumb is seen against it.
  function where(steps, v) {
    if (!v || !steps.length) return null;
    if (v <= steps[0]) return 0;
    for (let i = 1; i < steps.length; i++) {
      if (v <= steps[i]) return i - 1 + Math.log(v / steps[i - 1]) / Math.log(steps[i] / steps[i - 1]);
    }
    return steps.length;
  }

  function bar({ label, hint, steps, index, unlimited, text, onInput, mark }) {
    const value = h("strong", { class: "site-res-value" });
    const input = h("input", { type: "range", min: "0", max: String(steps), step: "1", value: String(index), "aria-label": label });
    const track = h("div", { class: "site-res-track" }, input);
    if (mark !== null && mark !== undefined && steps > 0) {
      // The thumb's centre travels inside the track less its own width.
      const m = h("span", { class: "site-res-mark", title: mark.title });
      m.style.left = `calc(9px + (100% - 18px) * ${Math.min(1, mark.at / steps)})`;
      track.append(m);
    }
    const paintValue = () => { value.textContent = text(Number(input.value)); };
    input.addEventListener("input", () => { onInput(Number(input.value)); dirty = true; paintValue(); paintFoot(); });
    paintValue();
    return h("div", { class: "site-res-bar" },
      h("div", { class: "site-res-head" }, h("span", null, label), value),
      track,
      h("div", { class: "site-res-scale small muted" }, h("span", null, unlimited[0]), h("span", null, unlimited[1])),
      hint);
  }

  const memNote = h("div", { class: "small" });
  const cpuNote = h("div", { class: "small muted" });
  const foot = h("div", { class: "form-actions" });
  const save = h("button", { type: "button", class: "btn primary" }, t("common.save"));
  const reset = h("button", { type: "button", class: "btn" }, t("res.reset"));
  foot.append(save, reset);

  function paintMemNote() {
    clear(memNote);
    const use = data && data.use;
    if (!use || !site) return;
    const parts = [t("res.memUse", { now: fmtBytes(use.memory), peak: fmtBytes(use.peak) })];
    memNote.className = "small muted";
    if (site.mem < memSteps.length && use.peak && memSteps[site.mem] < use.peak * 1.25) {
      memNote.className = "small level-warn";
      parts.push(t("res.memTight"));
    }
    if (use.oom_kills) parts.push(t("res.memKills", { n: use.oom_kills }));
    memNote.textContent = parts.join(" ");
  }
  function paintCpuNote() {
    cpuNote.textContent = cpuNow === null ? "" : t("res.cpuUse", { n: cpuNow.toFixed(cpuNow < 1 ? 2 : 1) });
  }
  function paintFoot() {
    paintMemNote();
    // While docker.* holds a container, saving as it is is how the page
    // takes over: its bars already show those numbers.
    const takeOver = pieces().some((d) => !ruled(d));
    save.disabled = !dirty && !takeOver;
    reset.disabled = !dirty;
  }

  // bars are a group's three; the site's carry what its group uses now,
  // a container's have no reading (it is not in the site's group).
  function bars(g, own) {
    const m = data.machine || {};
    const weightWord = (i) => t("res.weight." + i);
    const use = own ? data.use || null : null;
    return [
      bar({
        label: t("res.memory"), steps: memSteps.length, index: g.mem,
        unlimited: [fmtBytes(memSteps[0] || 0), t("res.noLimit")],
        text: (i) => (i === g.start.mem && g.from.memory && i < memSteps.length ? fmtBytes(parseSize(g.from.memory)) : i >= memSteps.length ? t("res.noLimitMem", { total: fmtBytes(m.memory) }) : fmtBytes(memSteps[i])),
        onInput: (i) => { g.mem = i; },
        mark: use && use.peak ? { at: where(memSteps, use.peak), title: t("res.markPeak", { n: fmtBytes(use.peak) }) } : null,
        hint: own ? h("div", null, memNote, h("div", { class: "small muted" }, t("res.memHandover"))) : null,
      }),
      bar({
        label: t("res.cpus"), steps: cpuSteps.length, index: g.cpu,
        unlimited: [t("res.cores", { n: cpuSteps[0] || "" }), t("res.noLimit")],
        text: (i) => (i >= cpuSteps.length ? t("res.noLimitCpu", { n: m.cpus }) : t("res.cores", { n: i === g.start.cpu && g.from.cpus ? g.from.cpus : cpuSteps[i] })),
        onInput: (i) => { g.cpu = i; },
        mark: own && cpuNow ? { at: where(cpuSteps, cpuNow), title: t("res.cpuUse", { n: cpuNow.toFixed(2) }) } : null,
        hint: own ? h("div", null, cpuNote, h("div", { class: "small muted" }, t("res.cpusHint"))) : null,
      }),
      bar({
        label: t("res.weight"), steps: WEIGHTS.length - 1, index: g.w,
        unlimited: [weightWord(0), weightWord(WEIGHTS.length - 1)],
        text: (i) => weightWord(i),
        onInput: (i) => { g.w = i; },
        hint: own ? h("div", { class: "small muted" }, t("res.weightHint")) : null,
      }),
    ];
  }

  function draw() {
    const m = data.machine || {};
    memSteps = MEMORY_STEPS.filter((s) => s < (m.memory || 0));
    cpuSteps = CPU_STEPS.filter((c) => c < (m.cpus || 1));
    if (!dirty) groups();
    const run = runPiece();
    const parts = [
      h("h2", null, t("res.title")),
      h("p", { class: "small muted" }, t("res.hint")),
      data.applied || run ? null : notice("warn", t("res.notApplied")),
      run && !ruled(run) ? notice("warn", t("res.dockerRules")) : null,
      run && ruled(run) ? notice("info", t("res.dockerFollows")) : null,
    ];
    if (containers.length) parts.push(h("h3", null, t("res.processes")), h("p", { class: "small muted" }, t("res.processesHint")));
    parts.push(...bars(site, true));
    for (const g of containers) {
      const d = pieces().find((p) => p.service === g.service);
      parts.push(
        h("h3", null, t("res.container", { name: g.service })),
        h("p", { class: ruled(d) ? "small muted" : "small level-warn" }, t(ruled(d) ? "res.containerHint" : "res.containerManifest")),
        ...bars(g, false));
    }
    parts.push(foot);
    clear(el).append(...parts.filter(Boolean));
    paintCpuNote();
    paintFoot();
  }

  async function load() {
    try { data = await api.get(path); } catch { el.hidden = true; return; }
    el.hidden = false;
    const use = data.use;
    if (use) {
      const now = { usec: use.cpu_usec, at: performance.now() };
      if (last && now.at > last.at) cpuNow = Math.max(0, (now.usec - last.usec) / ((now.at - last.at) * 1000));
      last = now;
    }
    if (dirty && el.childElementCount) { paintMemNote(); paintCpuNote(); } else draw();
  }

  async function write(limits) {
    try {
      await api.patch(`/sites/${enc(domain)}/manifest`, { limits });
      toast(t("res.saved"), "ok");
      dirty = false;
      await load();
    } catch (e) { toastError(e); }
  }
  save.addEventListener("click", () => write(toLimits()));
  reset.addEventListener("click", () => { dirty = false; draw(); });

  const tick = async () => {
    if (el.isConnected) seen = true;
    else if (seen) return;
    await load();
    setTimeout(tick, 5000);
  };
  tick();
  return el;
}
