// Singularity: the site handed whole to an agent. The operator writes a
// goal, switches it on and walks away; the agent decides everything else
// by itself until it says the goal is met. So this tab asks for one thing
// (the goal) and offers one way out (stop); the rest is for reading, on
// the day the operator wants to know what it did and why: how it ended,
// where it stands, its notebook and the journal it cannot write.

import { icon } from "../lib/icons.js";
import { h, clear, fmtTime, fmtAgo } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { onEvent } from "../lib/stream.js";
import { load, notice } from "../components/page.js";
import { confirm, field } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";
import { cardHead, saveBar, fold } from "./settings-kit.js";

function stateOf(st) {
  const m = st.mission || {}, s = st.state || {};
  if (!m.enabled) return { label: st.running ? t("sing.state.offFinishing") : t("sing.state.off"), cls: "muted" };
  if (st.running) return { label: t("sing.state.working"), cls: "level-ok" };
  if (s.skipped) return { label: t("sing.state.held"), cls: "level-warn" };
  if (s.next_wake) return { label: t("sing.state.next", { at: fmtTime(s.next_wake) }), cls: "" };
  return { label: t("sing.state.on"), cls: "level-ok" };
}

export function singularityTab(domain) {
  const base = `/sites/${enc(domain)}/singularity`;
  const endCard = h("div", { class: "card set-card" });
  const stateCard = h("div", { class: "card set-card" });
  const goalCard = h("div", { class: "card set-card" });
  const bookCard = h("div", { class: "card set-card" });
  const journalCard = h("div", { class: "card set-card" });
  const el = h("div", { class: "cards" }, endCard, stateCard, goalCard, bookCard, journalCard);
  endCard.hidden = true;

  const post = (path, msg) => async (e) => {
    const btn = (e && e.currentTarget) || document.createElement("button");
    btn.classList.add("busy");
    try { await api.post(`${base}/${path}`); if (msg) toast(msg, "ok"); await refresh(); } catch (err) { toastError(err); } finally { btn.classList.remove("busy"); }
  };
  const meter = (pct) => {
    const fill = h("div", { class: "fill" + (pct >= 80 ? " bad" : pct >= 60 ? " warn" : "") });
    fill.style.width = Math.max(0, Math.min(100, pct)) + "%";
    return h("div", { class: "meter" }, fill);
  };

  // How it ended, in its own words: the one thing it tells the operator,
  // so it leads the page once it is there.
  function renderEnd(st) {
    const m = st.mission;
    endCard.hidden = !m.status;
    if (!m.status) return;
    const done = m.status === "done";
    clear(endCard).append(
      cardHead(done ? t("sing.end.done") : t("sing.end.gaveUp"), t("sing.end.hint", { at: fmtTime(m.ended) })),
      h("pre", { class: "mono small pre-wrap" }, m.report || ""),
      notice("info", t("sing.end.now")));
  }

  function renderState(st) {
    const m = st.mission, s = st.state || {};
    const on = m.enabled;
    const actions = [];
    if (st.exists) {
      const toggle = h("button", { type: "button", class: "btn" + (on ? "" : " primary") }, icon(on ? "pause" : "play"), on ? t("sing.off") : t("sing.on"));
      toggle.addEventListener("click", async (e) => {
        const ev = { currentTarget: e.currentTarget };
        if (!on && !(await confirm({ title: t("sing.onQ", { name: domain }), body: t("sing.onBody"), confirmLabel: t("sing.on") }))) return;
        post(on ? "off" : "on", on ? t("sing.offDone") : t("sing.onDone"))(ev);
      });
      actions.push(toggle);
      if (on || st.running) {
        const stop = h("button", { type: "button", class: "btn danger" }, icon("stop"), t("sing.stop"));
        stop.addEventListener("click", async (e) => {
          const ev = { currentTarget: e.currentTarget };
          if (!(await confirm({ title: t("sing.stopQ", { name: domain }), body: t("sing.stopBody"), confirmLabel: t("sing.stop"), danger: true }))) return;
          post("stop", t("sing.stopped"))(ev);
        });
        const wake = h("button", { type: "button", class: "btn ghost" }, icon("refresh"), t("sing.wake"));
        wake.addEventListener("click", post("wake", t("sing.wakeDone")));
        actions.push(stop, wake);
      }
    }
    const s2 = stateOf(st);
    const lines = [];
    if (!st.exists) lines.push(notice("info", t("sing.intro")));
    else lines.push(h("p", null, h("strong", { class: s2.cls }, s2.label)));
    if (s.skipped && on) lines.push(notice("warn", t("sing.heldBack", { why: s.skipped })));
    if (s.last_result) lines.push(h("p", { class: "small" }, t("sing.lastTurn"), " ", s.last_result));
    if (s.turns) lines.push(h("p", { class: "small muted" }, t("sing.turns", { n: s.turns, since: fmtTime(m.created) })));
    if (s.session) {
      const id = s.session.split("#")[1] || "";
      lines.push(h("p", { class: "small" }, h("a", { href: `#/sites/${enc(domain)}/chat?c=${enc(id)}` }, t("sing.readSession"))));
    }
    if ((m.copies || []).length) lines.push(h("p", { class: "small muted" }, t("sing.copies", { list: m.copies.join(", ") })));
    const meters = [];
    if (st.exists) {
      for (const w of st.quota || []) {
        if (w.used < 0) continue;
        meters.push(h("div", { class: "usage-row" }, h("div", { class: "row" }, h("span", { class: "grow" }, t("autopilot.window", { name: w.label || w.name })), h("span", { class: "muted small" }, t("autopilot.windowOf", { pct: Math.round(w.used), stop: m.quota_percent || 80 }))), meter(w.used)));
      }
    }
    clear(stateCard).append(cardHead(t("sing.title"), t("sing.sub"), ...actions), ...lines, ...meters);
  }

  async function renderGoal(st) {
    const m = st.mission;
    const goal = h("textarea", { rows: 10, spellcheck: "true", placeholder: t("sing.goalPlaceholder") });
    goal.value = m.goal || "";
    const agents = await api.get("/agents").catch(() => ({ providers: [] }));
    const providers = (agents.providers || []).filter((x) => x.available || x.provider === m.provider);
    const prov = h("select", null, ...providers.map((x) => h("option", { value: x.provider }, x.provider)));
    prov.value = m.provider || "claude";
    const model = h("select");
    const fillModels = () => {
      const x = providers.find((y) => y.provider === prov.value);
      clear(model).append(h("option", { value: "" }, t("chat.defaultModel")), ...((x && x.models) || []).map((mo) => h("option", { value: mo }, mo)));
      model.value = (x && (x.models || []).includes(m.model)) ? m.model : "";
    };
    prov.addEventListener("change", fillModels);
    fillModels();
    const num = (v, min, max) => h("input", { type: "number", min: String(min), max: String(max), value: String(v || "") });
    const minM = num(m.min_minutes || 10, 1, 43200);
    const maxM = num(m.max_minutes || 10080, 1, 43200);
    const quota = num(m.quota_percent || 80, 1, 100);
    const save = h("button", { type: "button", class: "btn primary" }, t("common.save"));
    const bar = saveBar(save);
    save.addEventListener("click", async () => {
      save.classList.add("busy");
      try {
        await api.put(base, { goal: goal.value, provider: prov.value, model: model.value || undefined,
          min_minutes: Number(minM.value), max_minutes: Number(maxM.value), quota_percent: Number(quota.value) });
        bar.saved();
        await refresh();
      } catch (e) { toastError(e); } finally { save.classList.remove("busy"); }
    });
    if (st.exists) {
      const del = h("button", { type: "button", class: "btn ghost danger" }, icon("trash"), t("sing.forget"));
      del.addEventListener("click", async () => {
        if (!(await confirm({ title: t("sing.forgetQ", { name: domain }), body: t("sing.forgetBody"), confirmLabel: t("sing.forget"), danger: true }))) return;
        try { await api.del(base); const again = await refresh(); await renderGoal(again); await renderJournal(); } catch (e) { toastError(e); }
      });
      bar.el.append(del);
    }
    const form = h("div", null, field(t("sing.goal"), goal, t("sing.goalHint")),
      fold(t("sing.how"), t("sing.howNote", { quota: quota.value }), [
        h("div", { class: "form-row" }, field(t("automation.provider"), prov), field(t("automation.model"), model)),
        h("div", { class: "form-row" }, field(t("autopilot.minMinutes"), minM), field(t("autopilot.maxMinutes"), maxM)),
        h("div", { class: "form-row" }, field(t("autopilot.quota"), quota, t("autopilot.quotaHint"))),
      ]), bar.el);
    bar.watch(form);
    clear(goalCard).append(cardHead(t("sing.goalTitle"), t("sing.goalCardHint")), form);
  }

  function renderBook(st) {
    bookCard.hidden = !st.exists;
    clear(bookCard).append(cardHead(t("sing.notebook"), t("sing.notebookHint")),
      st.notebook ? h("pre", { class: "mono small pre-wrap" }, st.notebook) : h("p", { class: "hint" }, t("sing.notebookEmpty")));
  }

  async function renderJournal() {
    const list = (await api.get(`${base}/journal?limit=200`).catch(() => [])).slice().reverse();
    journalCard.hidden = !list.length;
    const items = list.map((e) => {
      const li = h("li", null,
        h("span", { class: "badge" }, e.kind),
        h("span", { class: e.kind === "refused" ? "level-warn" : "" }, e.message || ""),
        h("span", { class: "muted", title: fmtTime(e.at) }, fmtAgo(e.at, t)));
      if (e.commands && e.commands.length) {
        li.append(h("details", null, h("summary", { class: "small muted" }, t("sing.did", { n: e.commands.length })),
          h("pre", { class: "mono small pre-wrap" }, e.commands.map((c) => (c.startsWith("edit ") ? c : "$ " + c)).join("\n"))));
      }
      return li;
    });
    clear(journalCard).append(cardHead(t("sing.journal"), t("sing.journalHint")), h("ul", { class: "set-recent-list" }, ...items));
  }

  async function refresh() {
    const st = await api.get(base);
    renderEnd(st);
    renderState(st);
    renderBook(st);
    return st;
  }
  load(stateCard, async () => {
    const st = await refresh();
    await renderGoal(st);
    await renderJournal();
    return null;
  });
  let pending = null;
  const later = () => { clearTimeout(pending); pending = setTimeout(() => { refresh().catch(() => {}); renderJournal(); }, 800); };
  const subs = [
    onEvent("singularity.", (ev) => { if (ev.subject === domain) later(); }),
    onEvent("agent.", (ev) => { if ((ev.subject || "").startsWith(domain + "#") && /^agent\.(started|done|error)$/.test(ev.type)) later(); }),
  ];
  return { el, destroy() { clearTimeout(pending); subs.forEach((u) => u()); } };
}
