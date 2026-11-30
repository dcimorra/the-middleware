// Access, WAF and security for one site, in one tab with pills that jump
// to each section: forms over the manifest's access and waf sections,
// each saved with a PATCH that only touches its own key, and the security
// door's sections (site-security.js).

import { h, clear, copy } from "../lib/dom.js";
import { icon } from "../lib/icons.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { store } from "../lib/store.js";
import { field, toggle, confirm } from "../components/dialog.js";
import { notice } from "../components/page.js";
import { toast, toastError } from "../components/toast.js";
import { vpnSiteCard } from "./vpn.js";
import { securitySections } from "./site-security.js";
import { delegate } from "../lib/access.js";

const lines = (arr) => (arr || []).join("\n");
const parseLines = (s) => s.split(/[\n,]/).map((x) => x.trim()).filter(Boolean);

// protectionSections is the order the tab reads in, and the pills. The
// access rules come first because they are what a site is opened here
// for most; under attack has a pill of its own so that, on the day it is
// needed, it is one press away and not a scroll through three cards.
// A delegated user sees the sections their access opens: the security
// door, its blocks and the counts are the operator's.
const SECTIONS = [
  { key: "access", icon: "lock" },
  { key: "zones", icon: "door" },
  { key: "key", icon: "key" },
  { key: "waf", icon: "sliders" },
  { key: "attack", icon: "alert", operator: true },
  { key: "rules", icon: "bot", operator: true },
  { key: "blocks", icon: "ban", operator: true },
  { key: "seen", icon: "eye", operator: true },
  { key: "guests", icon: "folder" },
  { key: "vpn", icon: "wifi" },
];

// accessTab is the site's one tab for who gets in: access (password,
// addresses, countries, zones, key), the WAF's limits and the security
// door (under attack, robots, browsers, countries, paths, what it
// refused). They were three tabs ("Access and WAF", "Security") and a
// rule by country lived in two of them; one page with pills to jump
// between its sections says it is all one door.
export function accessTab(domain, focus) {
  const operator = !delegate();
  const sec = operator ? securitySections(domain) : null;
  const parts = {
    access: null, zones: null, waf: null,
    key: keyCard(domain), guests: guestsCard(domain), vpn: vpnSiteCard(domain),
  };
  const forms = accessForms(domain);
  parts.access = forms.access;
  parts.zones = forms.zones;
  parts.waf = forms.waf;
  if (sec) Object.assign(parts, { attack: sec.attack, rules: sec.rules, blocks: sec.blocks, seen: sec.seen });

  const shown = SECTIONS.filter((x) => parts[x.key] && (operator || !x.operator));
  const pills = h("nav", { class: "prot-pills", "aria-label": t("prot.sections") });
  const anchors = {};
  const wrapped = {};
  for (const x of shown) {
    const id = `prot-${x.key}`;
    const pill = h("button", { type: "button", class: "prot-pill", "aria-controls": id }, icon(x.icon, { size: 15 }), h("span", null, t("prot.pill." + x.key)));
    pill.addEventListener("click", () => go(x.key, true));
    pills.append(pill);
    anchors[x.key] = pill;
    // The access card, its zones heading and the limits card sit inside
    // their forms and are anchors as they are; the rest get a section.
    if (["access", "zones", "waf"].includes(x.key)) {
      parts[x.key].id = id;
      parts[x.key].classList.add("prot-anchor");
    } else {
      wrapped[x.key] = h("section", { id, class: "prot-anchor" }, parts[x.key]);
    }
  }
  // The page in reading order: who may come in (access, its zones, the
  // key), how much (the limits), then the security door, then who shares
  // the site's folder and the VPN.
  const order = ["key", "attack", "rules", "blocks", "seen", "guests", "vpn"];
  // The bar holds the background, the row inside it scrolls and fades:
  // a fade on the bar itself let the cards show through at its edge.
  const el = h("div", { class: "prot" }, h("div", { class: "prot-bar" }, pills),
    h("div", { class: "cards" }, forms.accessForm, wrapped.key, forms.wafForm, ...order.slice(1).map((k) => wrapped[k]).filter(Boolean)));
  const boxOf = (key) => document.getElementById(`prot-${key}`);

  // The row fades at an edge with more pills past it, as the site's tabs
  // above it do: cut flat, the last pill read as the last one.
  const edges = () => {
    const max = pills.scrollWidth - pills.clientWidth;
    pills.classList.toggle("more-left", pills.scrollLeft > 2);
    pills.classList.toggle("more-right", max - pills.scrollLeft > 2);
  };
  pills.addEventListener("scroll", edges, { passive: true });
  if (typeof ResizeObserver === "function") new ResizeObserver(edges).observe(pills);

  let current = "";
  function mark(key) {
    if (key === current) return;
    current = key;
    for (const [k, pill] of Object.entries(anchors)) {
      const on = k === key;
      pill.classList.toggle("on", on);
      if (on) pill.setAttribute("aria-current", "true"); else pill.removeAttribute("aria-current");
      // The live pill is kept in sight on a row narrower than the pills.
      if (on && (pill.offsetLeft < pills.scrollLeft || pill.offsetLeft + pill.offsetWidth > pills.scrollLeft + pills.clientWidth)) {
        pills.scrollTo({ left: pill.offsetLeft - 16, behavior: "smooth" });
      }
    }
  }
  // A press marks its pill at once and holds the mark while the page
  // scrolls there: the spy would otherwise light every pill on the way.
  let pressedUntil = 0;
  function go(key, smooth) {
    const target = boxOf(key);
    if (!target) return;
    mark(key);
    pressedUntil = Date.now() + 900;
    target.scrollIntoView({ behavior: smooth ? "smooth" : "auto", block: "start" });
  }
  // Scroll spy: the section whose top last passed under the pills is the
  // one being read. Measured on scroll rather than with an
  // IntersectionObserver, because sections are of very different heights
  // and "the most visible" lit the long rules card from far above it.
  let raf = 0;
  const spy = () => {
    raf = 0;
    if (Date.now() < pressedUntil) return;
    const line = pills.getBoundingClientRect().bottom + 24;
    let key = shown[0] && shown[0].key;
    for (const x of shown) {
      const box = boxOf(x.key);
      if (box && box.getBoundingClientRect().top <= line) key = x.key;
    }
    // At the very bottom the last sections can never reach the line.
    const se = document.scrollingElement || document.documentElement;
    if (se && se.scrollTop + window.innerHeight >= se.scrollHeight - 2) key = shown[shown.length - 1].key;
    mark(key);
  };
  const onScroll = () => { if (!raf) raf = requestAnimationFrame(spy); };
  window.addEventListener("scroll", onScroll, { passive: true });
  window.addEventListener("resize", onScroll, { passive: true });
  requestAnimationFrame(() => {
    if (focus && anchors[focus]) go(focus, false);
    else spy();
  });

  return {
    el,
    destroy() {
      window.removeEventListener("scroll", onScroll);
      window.removeEventListener("resize", onScroll);
      if (raf) cancelAnimationFrame(raf);
      if (sec) sec.destroy();
    },
  };
}

// accessForms are the access rules and the WAF's limits, each a form of
// its own with its own save, each a PATCH of its own key of the manifest
// only: a concurrent edit to run or deploy is never overwritten, and
// saving the limits does not send a password half typed above them.
function accessForms(domain) {
  const s = store.site(domain);
  const m = s.manifest || {};
  const access = m.access || {};
  const waf = m.waf || {};
  const rate = waf.rate || {};

  const password = h("input", { type: "password", autocomplete: "new-password", value: access.password || "" });
  const allow = h("textarea", { class: "mono", value: lines(access.allow), rows: "3" });
  const denyIPs = h("textarea", { class: "mono", value: lines(access.deny), rows: "3" });
  const deny = h("input", { type: "text", class: "mono", value: (access.deny_countries || []).join(", ") });
  // Zones: a path with its own password, message and addresses, asked on
  // top of the site's (access.routes). A list to edit, not JSON in a box:
  // with JSON only, protecting /admin alone was in practice impossible and
  // the operator protected all of the site or none of it.
  const zones = zonesEditor(access.routes || {});
  const zonesHead = h("h3", null, t("access.zones"));

  const requests = h("input", { type: "number", min: "0", value: rate.requests ?? "" });
  const window_ = h("input", { type: "text", class: "mono", placeholder: "1m", value: rate.window || "" });
  const burst = h("input", { type: "number", min: "0", value: rate.burst ?? "" });
  const maxBody = h("input", { type: "text", class: "mono", placeholder: "20m", value: waf.max_body || "" });
  // Off keeps the limits typed below, so switching it back on restores
  // them; they just do not apply while it is off.
  const off = toggle(t("access.wafOff"), { checked: !!waf.off });
  const limits = [requests, window_, burst, maxBody];
  const paintOff = () => limits.forEach((x) => { x.disabled = off.input.checked; });
  off.input.addEventListener("change", paintOff);
  paintOff();

  const accessCard = h("div", { class: "card" },
    h("h2", null, t("access.title")),
    h("p", { class: "small muted" }, t("access.hint")),
    field(t("access.password"), password, t("access.passwordHint")),
    field(t("access.allow"), allow, t("access.allowHint")),
    field(t("access.deny"), denyIPs, t("access.denyIPsHint")),
    field(t("access.denyCountries"), deny, t("access.denyHint")),
    zonesHead,
    h("p", { class: "small muted" }, t("access.zonesHint")),
    zones.el,
  );
  const accessErr = h("div", { class: "error-box", hidden: true, role: "alert" });
  const accessSave = h("button", { type: "submit", class: "btn primary" }, t("common.save"));
  accessCard.append(accessErr, h("div", { class: "form-actions" }, accessSave));
  const accessForm = h("form", { novalidate: true }, accessCard);

  const wafCard = h("div", { class: "card" },
    h("h2", null, t("access.wafTitle")),
    off.el,
    h("p", { class: "small muted" }, t("access.wafOffHint")),
    h("div", { class: "form-row site-limits" },
      field(t("access.rateRequests"), requests),
      field(t("access.rateWindow"), window_),
      field(t("access.rateBurst"), burst),
      field(t("access.maxBody"), maxBody, t("access.maxBodyHint")),
    ),
  );
  const wafErr = h("div", { class: "error-box", hidden: true, role: "alert" });
  const wafSave = h("button", { type: "submit", class: "btn primary" }, t("common.save"));
  wafCard.append(wafErr, h("div", { class: "form-actions" }, wafSave));
  const wafForm = h("form", { novalidate: true }, wafCard);

  async function patch(body, btn, err, okMsg) {
    btn.classList.add("busy");
    try {
      const updated = await api.patch(`/sites/${enc(domain)}/manifest`, body);
      if (updated && updated.domain) store.putSite(updated);
      toast(okMsg, "ok");
    } catch (ex) {
      err.textContent = ex.message;
      err.hidden = false;
    } finally { btn.classList.remove("busy"); }
  }

  accessForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    accessErr.hidden = true;
    let routesObj;
    try {
      routesObj = zones.value();
    } catch (ex) {
      accessErr.textContent = ex.message;
      accessErr.hidden = false;
      return;
    }
    const cur = (store.site(domain).manifest || {}).access || {};
    const newAccess = {};
    if (password.value) newAccess.password = password.value;
    // Not on this form, so carried as it was: the PATCH replaces the
    // whole access section and would drop it.
    if (cur.message) newAccess.message = cur.message;
    // The key has its own card; the form carries what the store holds,
    // which that card keeps current.
    if (cur.key) newAccess.key = cur.key;
    const al = parseLines(allow.value); if (al.length) newAccess.allow = al;
    const di = parseLines(denyIPs.value); if (di.length) newAccess.deny = di;
    const dc = parseLines(deny.value).map((x) => x.toUpperCase()); if (dc.length) newAccess.deny_countries = dc;
    if (routesObj && Object.keys(routesObj).length) newAccess.routes = routesObj;
    await patch({ access: newAccess }, accessSave, accessErr, t("access.saved"));
  });

  wafForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    wafErr.hidden = true;
    const curWaf = (store.site(domain).manifest || {}).waf || {};
    const newWaf = {};
    if (off.input.checked) newWaf.off = true;
    const r = {};
    if (requests.value !== "") r.requests = Number(requests.value);
    if (window_.value) r.window = window_.value.trim();
    if (burst.value !== "") r.burst = Number(burst.value);
    if (Object.keys(r).length) newWaf.rate = r;
    if (maxBody.value) newWaf.max_body = maxBody.value.trim();
    // Saving must not switch off a manifest under attack through the old
    // boolean; the under-attack switch moves it to `attack`.
    if (curWaf.under_attack && !(store.site(domain).manifest || {}).attack) newWaf.under_attack = true;
    await patch({ waf: newWaf }, wafSave, wafErr, t("access.wafSaved"));
  });

  return { accessForm, wafForm, access: accessCard, zones: zonesHead, waf: wafCard };
}

// keyCard hides the site behind a key in its address: without it once,
// its names answer like a name the house does not serve. The key is made
// by the house and shown once here; the manifest keeps its hash.
function keyCard(domain) {
  const el = h("div", { class: "card" });
  let shown = null;
  const refresh = async () => {
    try { store.putSite(await api.get(`/sites/${enc(domain)}`)); } catch { /* the next load shows it */ }
    paint();
  };
  const turnOn = async (again) => {
    if (!(await confirm({ title: again ? t("siteKey.newQ") : t("siteKey.onQ"), body: t("siteKey.onBody"), confirmLabel: again ? t("siteKey.new") : t("siteKey.on") }))) return;
    try {
      const r = await api.post(`/sites/${enc(domain)}/access/key`, {});
      shown = r.url;
      await refresh();
    } catch (e) { toastError(e); }
  };
  function paint() {
    const on = Boolean(((store.site(domain).manifest || {}).access || {}).key);
    const actions = [];
    if (on) {
      const again = h("button", { type: "button", class: "btn sm" }, icon("refresh"), t("siteKey.new"));
      again.addEventListener("click", () => turnOn(true));
      const off = h("button", { type: "button", class: "btn sm danger ghost" }, t("siteKey.off"));
      off.addEventListener("click", async () => {
        if (!(await confirm({ title: t("siteKey.offQ"), body: t("siteKey.offBody"), confirmLabel: t("siteKey.off"), danger: true }))) return;
        try { await api.del(`/sites/${enc(domain)}/access/key`); shown = null; toast(t("siteKey.offDone"), "ok"); await refresh(); } catch (e) { toastError(e); }
      });
      actions.push(again, off);
    } else {
      const btn = h("button", { type: "button", class: "btn sm primary" }, icon("lock"), t("siteKey.on"));
      btn.addEventListener("click", () => turnOn(false));
      actions.push(btn);
    }
    const body = [];
    if (on) body.push(notice("ok", t("siteKey.isOn")));
    if (shown) {
      const url = shown;
      const box = h("textarea", { class: "mono code-box", rows: "2", readonly: true }, url);
      const cp = h("button", { type: "button", class: "btn sm" }, icon("copy"), t("common.copy"));
      cp.addEventListener("click", async () => {
        if (await copy(url)) { toast(t("common.copied"), "ok"); return; }
        box.select();
        toast(t("common.copyFailed"), "bad");
      });
      body.push(h("p", { class: "small" }, t("siteKey.once")), box, h("div", { class: "row" }, cp));
    }
    clear(el).append(
      h("div", { class: "row" }, h("h2", { class: "grow" }, t("siteKey.title")), ...actions),
      h("p", { class: "small muted" }, t("siteKey.hint")),
      ...body);
  }
  paint();
  return el;
}

// guestsCard is who this site takes in: other sites of its node that get
// its folder in their own jail, to read or to write. It is drawn on the
// site that is entered and nowhere else, because that is where it is
// decided: the sites this one enters are listed below as a fact, with no
// button, since only their owners can change them.
function guestsCard(domain) {
  const el = h("div", { class: "card guests-card" });
  const base = `/sites/${enc(domain)}/guests`;
  let view = null;
  let failed = null;
  const levelWord = (lv) => t(lv === "write" ? "guests.write" : "guests.read");
  const apply = async (fn, done) => {
    try { view = await fn(); failed = null; if (done) toast(done, "ok"); } catch (e) { toastError(e); }
    paint();
  };
  const set = async (site, level, was) => {
    if (level === "write" && was !== "write") {
      const ok = await confirm({ title: t("guests.writeQ", { site }), body: t("guests.writeBody", { site, domain }), confirmLabel: t("guests.writeConfirm") });
      if (!ok) { paint(); return; }
    }
    await apply(() => api.put(`${base}/${enc(site)}`, { level }), t(was ? "guests.changed" : "guests.added", { site }));
  };
  function levelSelect(value, label) {
    const sel = h("select", { class: "auto", "aria-label": label },
      h("option", { value: "read" }, t("guests.read")),
      h("option", { value: "write" }, t("guests.write")));
    sel.value = value;
    return sel;
  }
  function paint() {
    const head = [
      h("h2", null, t("guests.title")),
      h("p", { class: "small muted" }, t("guests.hint", { domain })),
    ];
    if (failed) { clear(el).append(...head, notice("bad", failed)); return; }
    if (!view) { clear(el).append(...head, h("p", { class: "small muted" }, t("common.loading"))); return; }
    const body = [];
    if (view.guests.length) {
      body.push(h("ul", { class: "site-addr-list guests-list" }, ...view.guests.map((g) => {
        const sel = levelSelect(g.level, t("guests.levelOf", { site: g.site }));
        sel.addEventListener("change", () => set(g.site, sel.value, g.level));
        const rm = h("button", { type: "button", class: "icon-btn", "aria-label": t("guests.removeOf", { site: g.site }), title: t("guests.remove") }, icon("x", { size: 16 }));
        rm.addEventListener("click", async () => {
          if (!(await confirm({ title: t("guests.removeQ", { site: g.site }), body: t("guests.removeBody", { site: g.site, domain }), confirmLabel: t("guests.remove"), danger: true }))) return;
          await apply(() => api.del(`${base}/${enc(g.site)}`), t("guests.removed", { site: g.site }));
        });
        return h("li", { class: "site-addr" },
          icon(g.level === "write" ? "edit" : "eye", { size: 16 }),
          h("code", { class: "grow" }, g.site),
          g.here ? null : h("span", { class: "badge warn", title: t("guests.absentHint") }, t("guests.absent")),
          sel, rm);
      })));
    } else {
      body.push(h("div", { class: "empty guests-empty" }, icon("door"), h("strong", null, t("guests.none")), h("div", null, t("guests.noneHint"))));
    }
    if (view.candidates.length) {
      const pick = h("select", { "aria-label": t("guests.pick") },
        h("option", { value: "" }, t("guests.pick")),
        ...view.candidates.map((c) => h("option", { value: c }, c)));
      const level = levelSelect("read", t("guests.level"));
      const add = h("button", { type: "submit", class: "btn primary", disabled: true }, icon("plus"), t("guests.add"));
      pick.addEventListener("change", () => { add.disabled = !pick.value; });
      const form = h("form", { class: "guests-add", novalidate: true }, pick, level, add);
      form.addEventListener("submit", (e) => {
        e.preventDefault();
        if (pick.value) set(pick.value, level.value, "");
      });
      body.push(form);
    } else if (!view.guests.length) {
      body.push(h("p", { class: "small muted" }, t("guests.noCandidates")));
    }
    body.push(h("dl", { class: "guests-levels" },
      h("dt", null, icon("eye", { size: 16 }), t("guests.read")), h("dd", null, t("guests.readHint")),
      h("dt", null, icon("edit", { size: 16 }), t("guests.write")), h("dd", null, t("guests.writeHint"))));
    if (view.hosts.length) {
      body.push(
        h("h3", null, t("guests.hostsTitle")),
        h("p", { class: "small muted" }, t("guests.hostsHint")),
        h("ul", { class: "site-addr-list guests-list" }, ...view.hosts.map((g) => h("li", { class: "site-addr" },
          icon("door", { size: 16 }),
          h("a", { class: "grow", href: `#/sites/${enc(g.site)}/access` }, h("code", null, g.site)),
          h("span", { class: "badge " + (g.write ? "accent" : "info") }, levelWord(g.write ? "write" : "read"))))));
    }
    clear(el).append(...head, ...body);
  }
  paint();
  api.get(base).then((v) => { view = v; paint(); }, (e) => { failed = e.message || String(e); paint(); });
  return el;
}

// zonesEditor edits access.routes as rows: path, password, message, allowed
// addresses. A password left empty keeps the one the zone has (the
// manifest holds its hash, never shown); "remove password" drops it.
function zonesEditor(routes) {
  const list = h("div", { class: "stack-sm" });
  const add = h("button", { type: "button", class: "btn sm" }, icon("plus"), t("access.zoneAdd"));
  const el = h("div", { class: "stack-sm zones" }, list, add);
  const rows = [];

  function row(path, ra) {
    ra = ra || {};
    const hadPassword = Boolean(ra.password);
    let dropPassword = false;
    const pathIn = h("input", { type: "text", class: "mono", value: path || "", placeholder: "/admin", autocomplete: "off", spellcheck: "false" });
    const pw = h("input", { type: "password", autocomplete: "new-password", placeholder: hadPassword ? t("access.zoneKeep") : "" });
    const msg = h("input", { type: "text", value: ra.message || "", placeholder: t("access.zoneMessagePh") });
    const allow = h("textarea", { class: "mono", rows: "2", value: lines(ra.allow), placeholder: "203.0.113.0/24" });
    const state = h("span", { class: "badge " + (hadPassword ? "ok" : "") }, t(hadPassword ? "access.zoneHasPassword" : "access.zoneNoPassword"));
    const dropBtn = h("button", { type: "button", class: "btn sm ghost", hidden: !hadPassword }, t("access.zoneDropPassword"));
    dropBtn.addEventListener("click", () => {
      dropPassword = true;
      state.className = "badge warn";
      state.textContent = t("access.zoneWillDrop");
      dropBtn.hidden = true;
    });
    const remove = h("button", { type: "button", class: "btn sm ghost", "aria-label": t("access.zoneRemove") }, icon("trash"), t("access.zoneRemove"));
    const box = h("div", { class: "zone" },
      h("div", { class: "zone-head" }, field(t("access.zonePath"), pathIn), h("div", { class: "row" }, state, dropBtn, remove)),
      h("div", { class: "form-row" }, field(t("access.zonePassword"), pw), field(t("access.zoneMessage"), msg)),
      field(t("access.zoneAllow"), allow, t("access.zoneAllowHint")));
    const r = {
      box,
      value() {
        const p = pathIn.value.trim();
        if (!p) return null;
        if (!p.startsWith("/")) throw new Error(t("access.zoneBadPath", { path: p }));
        const out = { ...ra };
        delete out.password;
        if (pw.value) out.password = pw.value;
        else if (hadPassword && !dropPassword) out.password = ra.password;
        if (msg.value.trim()) out.message = msg.value.trim(); else delete out.message;
        const al = parseLines(allow.value);
        if (al.length) out.allow = al; else delete out.allow;
        if (!out.password && !(out.allow && out.allow.length) && !(out.deny && out.deny.length)) {
          throw new Error(t("access.zoneEmpty", { path: p }));
        }
        return [p, out];
      },
    };
    remove.addEventListener("click", () => {
      rows.splice(rows.indexOf(r), 1);
      box.remove();
      paintEmpty();
    });
    rows.push(r);
    list.append(box);
    return r;
  }
  const empty = h("p", { class: "site-none" }, t("access.zonesNone"));
  function paintEmpty() { empty.hidden = rows.length > 0; }
  list.append(empty);
  for (const [p, ra] of Object.entries(routes)) row(p, ra);
  paintEmpty();
  add.addEventListener("click", () => { row("", {}).box.querySelector("input").focus(); paintEmpty(); });
  return {
    el,
    value() {
      const out = {};
      for (const r of rows) {
        const v = r.value();
        if (!v) continue;
        if (out[v[0]]) throw new Error(t("access.zoneTwice", { path: v[0] }));
        out[v[0]] = v[1];
      }
      return Object.keys(out).length ? out : undefined;
    },
  };
}
