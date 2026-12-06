// The node's disk maintenance: the button, the last run (what it freed,
// where the space is, what the AI made of it) and, folded, when it runs
// by itself and how far it reaches. Per node like the rest of Sistema:
// the API it asks is the node's the panel is on.

import { icon } from "../lib/icons.js";
import { h, clear, fmtBytes, fmtAgo, fmtTime } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api } from "../lib/api.js";
import { onEvent } from "../lib/stream.js";
import { render as renderMd } from "../lib/markdown.js";
import { field, toggle } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";
import { cardHead, saveBar, fold } from "./settings-kit.js";

export function maintenanceCard() {
  const el = h("div", { class: "card sys-card maint-card" });
  const subs = [];
  let timer = null;

  const stepLine = (s) => {
    const name = t("maint.step." + s.name);
    let detail;
    if (s.error) detail = h("span", { class: "level-error" }, s.error);
    else if (s.skipped) detail = h("span", { class: "muted" }, t("maint.skip." + s.skipped));
    else detail = h("span", { class: "muted" }, [s.removed ? t("maint.removed", { n: s.removed }) : "", s.detail || ""].filter(Boolean).join(" · "));
    return h("li", { class: "maint-step" },
      h("span", { class: "maint-step-name" }, name),
      h("span", { class: "maint-step-freed mono" + (s.freed > 0 ? " ok" : "") }, s.freed > 0 ? "−" + fmtBytes(s.freed) : "0"),
      detail);
  };

  // Each folder against the biggest one as a bar: what fills the disk is
  // seen before it is read. Against the whole disk every bar was a dot.
  const usageList = (items, total, n) => h("ul", { class: "maint-usage" }, ...items.slice(0, n).map((u) => {
    const fill = h("span", { class: "maint-usage-fill" });
    fill.style.width = (total ? Math.min(100, (u.bytes / total) * 100) : 0).toFixed(1) + "%";
    return h("li", null,
      h("code", { class: "maint-usage-path", title: u.path }, u.path),
      h("span", { class: "maint-usage-bar", "aria-hidden": "true" }, fill),
      h("span", { class: "mono maint-usage-size" }, fmtBytes(u.bytes)));
  }));

  function renderAI(ai) {
    if (!ai) return null;
    const head = h("div", { class: "maint-ai-head" }, icon("sparkles", { size: 16 }), h("strong", null, t("maint.ai.title")),
      ai.conversation ? h("a", { href: "#/house", class: "small" }, t("maint.ai.open")) : null);
    if (ai.state === "running") return h("div", { class: "maint-ai" }, head, h("p", { class: "muted" }, t("maint.ai.running")));
    if (ai.state === "failed") return h("div", { class: "maint-ai" }, head, h("p", { class: "level-error" }, t("maint.ai.failed", { error: ai.error || "" })));
    return h("div", { class: "maint-ai" }, head, renderMd(ai.text || "", { breaks: true }).el);
  }

  function renderReport(r) {
    if (!r) return h("p", { class: "sys-none" }, icon("info", { size: 16 }), t("maint.never"));
    const sys = r.system || null;
    const steps = [...(r.steps || []), ...((sys && sys.steps) || []).map((s) => ({ ...s, name: "sys_" + s.name }))];
    const disk = r.after && r.after.total ? r.after : r.before;
    const freePct = disk && disk.total ? Math.round((disk.free / disk.total) * 100) : null;
    const top = (sys && sys.top) || [];
    const houseTotal = (r.house && r.house[0] && r.house[0].bytes) || 0;
    return h("div", { class: "stack-sm" },
      h("p", { class: "maint-summary" },
        r.running ? h("span", { class: "badge" }, t("maint.running")) : h("strong", null, t("maint.freed", { size: fmtBytes(r.freed || 0) })),
        " ",
        h("span", { class: "muted", title: fmtTime(r.started) }, t("maint.when", { ago: fmtAgo(r.started, t), how: t("maint.trigger." + r.trigger) })),
        freePct !== null && !r.running ? h("span", { class: "muted" }, " · " + t("maint.freeNow", { pct: freePct, free: fmtBytes(disk.free) })) : null),
      r.system_error ? h("p", { class: "level-warn small" }, icon("alert", { size: 14 }), " ", t("maint.systemError", { error: r.system_error })) : null,
      steps.length ? h("ul", { class: "maint-steps" }, ...steps.map(stepLine)) : null,
      top.length ? h("div", null,
        h("h3", { class: "maint-h" }, t(sys.root ? "maint.whereRoot" : "maint.whereUser")),
        usageList(top, top[0].bytes, 10)) : null,
      (r.house || []).length ? fold(t("maint.house"), fmtBytes(houseTotal), [usageList(r.house, houseTotal, 25)]) : null,
      renderAI(r.ai));
  }

  function settingsFold(st, ai) {
    const every = h("select", null, ...["", "daily", "weekly", "monthly"].map((v) => h("option", { value: v }, t("maint.every." + (v || "off")))));
    every.value = st.every || "";
    const at = h("input", { type: "time", value: st.at || "04:00", step: "60" });
    const system = toggle(t("maint.system"), { checked: Boolean(st.system) });
    const withAI = toggle(t("maint.aiAlways"), { checked: Boolean(st.ai), disabled: !ai });
    const eventsDays = h("input", { type: "number", min: "1", max: "3650", value: st.events_days || 90, class: "num-input" });
    const accessDays = h("input", { type: "number", min: "0", max: "3650", value: st.access_days || 0, class: "num-input" });
    const journal = h("input", { type: "number", min: "50", max: "100000", step: "50", value: st.journal_mb || 500, class: "num-input" });
    const save = h("button", { type: "button", class: "btn primary" }, t("common.save"));
    const bar = saveBar(save);
    const sync = () => { at.disabled = !every.value; };
    every.addEventListener("change", sync);
    sync();
    save.addEventListener("click", async () => {
      save.classList.add("busy");
      try {
        const cur = await api.get("/settings");
        await api.put("/settings", { ...cur, maintenance: {
          every: every.value || undefined, at: at.value || undefined, system: system.input.checked, ai: withAI.input.checked,
          events_days: Number(eventsDays.value), access_days: Number(accessDays.value), journal_mb: Number(journal.value),
        } });
        bar.saved();
        refresh(true);
      } catch (e) { toastError(e); } finally { save.classList.remove("busy"); }
    });
    const body = [
      h("div", { class: "form-row" }, field(t("maint.everyLabel"), every), field(t("maint.at"), at, t("maint.atHint"))),
      h("div", { class: "field" }, system.el, h("p", { class: "hint" }, t("maint.systemHint"))),
      h("div", { class: "field" }, withAI.el, h("p", { class: "hint" }, t(ai ? "maint.aiHint" : "maint.aiNone"))),
      h("div", { class: "form-row" },
        field(t("maint.eventsDays"), eventsDays, t("maint.eventsDaysHint")),
        field(t("maint.accessDays"), accessDays, t("maint.accessDaysHint")),
        field(t("maint.journal"), journal, t("maint.journalHint"))),
      bar.el,
    ];
    const note = st.every ? t("maint.schedNote", { every: t("maint.every." + st.every), at: st.at || "04:00" }) : t("maint.schedOff");
    const f = fold(t("maint.settings"), note, body);
    bar.watch(f);
    return f;
  }

  // The settings are drawn once, and again only after a save: a card
  // that redraws every few seconds while a run goes on would throw away
  // what the operator was typing, and close the fold under them.
  let settingsEl = null;
  async function refresh(redrawSettings) {
    let st;
    try { st = await api.get("/maintenance"); } catch (e) { clear(el).append(cardHead(t("maint.title"), t("maint.hint")), h("p", { class: "muted small" }, e.message)); return; }
    const last = (st.reports || [])[0];
    const busyNow = st.running || (last && last.running);
    const aiBusy = last && last.ai && last.ai.state === "running";
    const runBtn = h("button", { type: "button", class: "btn primary", disabled: busyNow }, icon("play"), t("maint.run"));
    const aiBtn = h("button", { type: "button", class: "btn", disabled: busyNow || aiBusy || !st.ai, title: st.ai ? "" : t("maint.aiNone") }, icon("sparkles"), t("maint.runAI"));
    if (busyNow) runBtn.classList.add("busy");
    const go = (ai) => async () => {
      try { await api.post("/maintenance/run", { ai }); toast(t(ai ? "maint.startedAI" : "maint.started"), "ok"); refresh(); }
      catch (e) { toastError(e); }
    };
    runBtn.addEventListener("click", go(false));
    aiBtn.addEventListener("click", go(true));
    const next = st.next && !st.next.startsWith("0001") ? t("maint.next", { when: new Date(st.next).toLocaleString(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" }) }) : t("maint.manualOnly");
    clear(el).append(
      cardHead(t("maint.title"), t("maint.hint")),
      h("p", { class: "small muted maint-next" }, icon("clock", { size: 14 }), " ", next),
      renderReport(last),
      h("div", { class: "form-actions" }, runBtn, aiBtn));
    if (!settingsEl || redrawSettings === true) {
      const open = settingsEl ? settingsEl.open : false;
      settingsEl = settingsFold(st.settings || {}, st.ai);
      settingsEl.open = open;
    }
    el.append(settingsEl);
    // While something is under way the card follows it; the events say
    // when it ends, and this covers a tab that missed them.
    clearTimeout(timer);
    if (busyNow || aiBusy) timer = setTimeout(refresh, 5000);
  }

  refresh(true);
  subs.push(onEvent("maintenance.", () => refresh()));
  return { el, destroy() { clearTimeout(timer); subs.forEach((u) => u()); } };
}
