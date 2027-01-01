// The machine's own updates: what is pending, what ran and who ran it,
// when the machine and the supervisor started again and why, the buttons
// (look now, install now, reboot) and, folded, whether the house installs
// them itself and when. Per node like the rest of Sistema: the API it
// asks is the node's the panel is on.

import { icon } from "../lib/icons.js";
import { h, clear, fmtAgo, fmtTime } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api } from "../lib/api.js";
import { onEvent } from "../lib/stream.js";
import { field, toggle, confirm } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";
import { cardHead, saveBar, fold } from "./settings-kit.js";

const zero = (iso) => !iso || iso.startsWith("0001");
const ago = (iso) => h("span", { title: fmtTime(iso) }, fmtAgo(iso, t));
const short = (iso) => new Date(iso).toLocaleString(undefined, { weekday: "short", day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" });

export function osUpdatesCard() {
  const el = h("div", { class: "card sys-card sysup-card" });
  const subs = [];
  let timer = null;

  // Four facts, each coloured by what it asks of the operator: what is
  // waiting, whether the machine waits for a reboot, who installs, and
  // when it last started.
  function facts(st, res) {
    const sec = st.pending.filter((p) => p.security).length;
    const pending = st.pending.length
      ? fact(sec ? "warn" : "info", "download", t("sysup.pending", { n: st.pending.length }), sec ? t("sysup.pendingSec", { n: sec }) : t("sysup.pendingNoSec"))
      : fact("ok", "check", t("sysup.upToDate"), st.refresh_error ? t("sysup.listsOld") : t("sysup.checked", { ago: fmtAgo(st.checked, t) }));
    let reboot;
    if (!zero(st.reboot_scheduled)) reboot = fact("warn", "power", t("sysup.rebootScheduled"), short(st.reboot_scheduled));
    else if (st.reboot_required) reboot = fact("warn", "power", t("sysup.rebootRequired"), zero(st.reboot_since) ? "" : t("sysup.since", { ago: fmtAgo(st.reboot_since, t) }));
    else reboot = fact("ok", "power", t("sysup.rebootNo"), zero(st.booted) ? "" : t("sysup.booted", { ago: fmtAgo(st.booted, t) }));
    const cfg = res.settings || {};
    let who;
    if (cfg.managed) who = fact("ok", "shield", t("sysup.whoHouse"), cfg.every === "manual" ? t("sysup.whoManual") : t("sysup.whoWhen", { every: t("sysup.every." + cfg.every), at: cfg.at, what: t(cfg.security ? "sysup.whatSec" : "sysup.whatAll") }));
    else if (st.unattended) who = fact("info", "shield", t("sysup.whoDistro"), t("sysup.whoDistroHint"));
    else who = fact("warn", "shield", t("sysup.whoNobody"), t("sysup.whoNobodyHint"));
    const guard = st.needrestart
      ? fact(st.guarded ? "ok" : "warn", "refresh", t(st.guarded ? "sysup.guarded" : "sysup.unguarded"), t(st.guarded ? "sysup.guardedHint" : "sysup.unguardedHint"))
      : null;
    return h("div", { class: "sysup-facts" }, pending, reboot, who, guard);
  }
  function fact(kind, ico, title, sub) {
    return h("div", { class: "sysup-fact " + kind }, icon(ico, { size: 18 }),
      h("div", null, h("strong", null, title), sub ? h("span", { class: "small muted" }, sub) : null));
  }

  const pkgLine = (p) => h("li", { class: "sysup-pkg" },
    h("code", { class: "sysup-pkg-name" }, p.name),
    h("span", { class: "mono small muted sysup-pkg-ver" }, p.from ? p.from + " → " + (p.to || "") : (p.to || "")),
    p.security ? h("span", { class: "badge warn" }, t("sysup.security")) : null);

  function pendingFold(st) {
    if (!st.pending.length) return null;
    return fold(t("sysup.pendingTitle"), String(st.pending.length), [h("ul", { class: "sysup-pkgs" }, ...st.pending.map(pkgLine))]);
  }

  const originBadge = (o) => h("span", { class: "badge " + (o === "house" ? "accent" : o === "unattended" ? "info" : "") }, t("sysup.origin." + o));

  function historyFold(st) {
    const list = st.history || [];
    const rows = list.slice(0, 40).map((e) => {
      const counts = [
        e.upgraded && e.upgraded.length ? t("sysup.nUpgraded", { n: e.upgraded.length }) : "",
        e.installed && e.installed.length ? t("sysup.nInstalled", { n: e.installed.length }) : "",
        e.removed && e.removed.length ? t("sysup.nRemoved", { n: e.removed.length }) : "",
      ].filter(Boolean).join(" · ") || t("sysup.nothing");
      const pkgs = [...(e.upgraded || []), ...(e.installed || []), ...(e.removed || []).map((p) => ({ ...p, removed: true }))];
      return h("details", { class: "sysup-entry" },
        h("summary", null,
          h("span", { class: "mono small sysup-when", title: fmtTime(e.start) }, short(e.start)),
          originBadge(e.origin),
          h("span", { class: "small" + (e.error ? " level-error" : "") }, e.error ? t("sysup.failed") : counts)),
        h("div", { class: "sysup-entry-body" },
          e.command ? h("p", { class: "small muted" }, h("code", null, e.command), e.requested_by ? " · " + e.requested_by : "") : null,
          e.error ? h("p", { class: "small level-error" }, e.error) : null,
          pkgs.length ? h("ul", { class: "sysup-pkgs" }, ...pkgs.map(pkgLine)) : null));
    });
    const note = list.length ? t("sysup.historyNote", { n: list.length, ago: fmtAgo(list[0].start, t) }) : t("sysup.historyNone");
    return fold(t("sysup.history"), note, rows.length ? rows : [h("p", { class: "muted small" }, t("sysup.historyNone"))]);
  }

  // The machine's boots and the supervisor's starts on one line of time:
  // what the operator came here for after a morning of restarts.
  function restartsFold(st, res) {
    const rows = [];
    for (const b of st.boots || []) rows.push({ at: b, kind: "boot" });
    for (const r of res.restarts || []) if (r.cause !== "boot") rows.push({ at: r.at, kind: "start", r });
    rows.sort((a, b) => new Date(b.at) - new Date(a.at));
    const cutoff = Date.now() - 30 * 86400 * 1000;
    const recent = rows.filter((x) => new Date(x.at).getTime() >= cutoff);
    const bySystem = recent.filter((x) => x.r && x.r.cause === "packages").length;
    const items = recent.slice(0, 60).map((x) => {
      let what;
      if (x.kind === "boot") what = h("span", null, icon("power", { size: 14 }), " ", t("sysup.boot"));
      else if (x.r.cause === "packages") what = h("span", null, t("sysup.cause.packages", { who: t("sysup.origin." + (x.r.origin || "operator")) }), x.r.packages && x.r.packages.length ? h("span", { class: "muted" }, " (" + x.r.packages.join(", ") + ")") : null);
      else what = h("span", null, t("sysup.cause." + x.r.cause));
      return h("li", { class: "sysup-restart" + (x.r && x.r.cause === "packages" ? " warn" : "") },
        h("span", { class: "mono small sysup-when", title: fmtTime(x.at) }, short(x.at)), what);
    });
    const note = bySystem ? t("sysup.restartsBySystem", { n: recent.length, s: bySystem }) : t("sysup.restartsNote", { n: recent.length });
    return fold(t("sysup.restarts"), note, items.length ? [h("ul", { class: "sysup-restarts" }, ...items)] : [h("p", { class: "muted small" }, t("sysup.restartsNone"))]);
  }

  function lastRunFold(res) {
    const r = (res.runs || []).find((x) => x.action === "upgrade");
    if (!r || r.running) return null;
    const head = r.ok ? t("sysup.lastRunOk", { ago: fmtAgo(r.started, t), n: r.upgraded || 0 }) : t("sysup.lastRunFailed", { ago: fmtAgo(r.started, t) });
    return fold(t("sysup.lastRun"), head, [
      r.error ? h("p", { class: "small level-error" }, r.error) : null,
      r.output ? h("pre", { class: "sysup-output mono small" }, r.output) : h("p", { class: "muted small" }, t("sysup.noOutput")),
    ]);
  }

  function settingsFold(cfg) {
    const managed = toggle(t("sysup.managed"), { checked: Boolean(cfg.managed) });
    const every = h("select", null, ...["daily", "weekly", "manual"].map((v) => h("option", { value: v }, t("sysup.every." + v))));
    every.value = cfg.every || "daily";
    const at = h("input", { type: "time", value: cfg.at || "05:00", step: "60" });
    const what = h("select", null, h("option", { value: "all" }, t("sysup.whatAll")), h("option", { value: "security" }, t("sysup.whatSec")));
    what.value = cfg.security ? "security" : "all";
    const reboot = toggle(t("sysup.reboot"), { checked: Boolean(cfg.reboot) });
    const rebootAt = h("input", { type: "time", value: cfg.reboot_at || "05:30", step: "60" });
    const save = h("button", { type: "button", class: "btn primary" }, t("common.save"));
    const bar = saveBar(save);
    const sync = () => {
      const on = managed.input.checked;
      every.disabled = !on;
      what.disabled = !on;
      at.disabled = !on || every.value === "manual";
      rebootAt.disabled = !reboot.input.checked;
    };
    [managed.input, every, reboot.input].forEach((x) => x.addEventListener("change", sync));
    sync();
    save.addEventListener("click", async () => {
      save.classList.add("busy");
      try {
        const cur = await api.get("/settings");
        await api.put("/settings", { ...cur, system_updates: {
          managed: managed.input.checked, every: every.value, at: at.value || undefined,
          security: what.value === "security", reboot: reboot.input.checked, reboot_at: rebootAt.value || undefined,
        } });
        bar.saved(t("sysup.savedNote"));
        refresh(true);
      } catch (e) { toastError(e); } finally { save.classList.remove("busy"); }
    });
    const body = [
      h("div", { class: "field" }, managed.el, h("p", { class: "hint" }, t("sysup.managedHint"))),
      h("div", { class: "form-row" }, field(t("sysup.everyLabel"), every), field(t("sysup.at"), at, t("sysup.atHint")), field(t("sysup.whatLabel"), what)),
      h("div", { class: "field" }, reboot.el, h("p", { class: "hint" }, t("sysup.rebootHint"))),
      h("div", { class: "form-row" }, field(t("sysup.rebootAt"), rebootAt, t("sysup.atHint"))),
      bar.el,
    ];
    const note = cfg.managed ? t("sysup.noteHouse") : t("sysup.noteDistro");
    const f = fold(t("sysup.settings"), note, body);
    bar.watch(f);
    return f;
  }

  // As the disk maintenance: the settings are drawn once and again only
  // after a save, so a refresh while an install runs does not throw away
  // what the operator was typing.
  let settingsEl = null;
  async function refresh(redrawSettings) {
    let res;
    try { res = await api.get("/system/os-updates"); } catch (e) { clear(el).append(cardHead(t("sysup.title"), t("sysup.hint")), h("p", { class: "muted small" }, e.message)); return; }
    const st = res.status ? { ...res.status, pending: res.status.pending || [] } : null;
    const running = res.running;
    const checkBtn = h("button", { type: "button", class: "btn", disabled: Boolean(running) }, icon("refresh"), t("sysup.check"));
    const installBtn = h("button", { type: "button", class: "btn" + (st && st.pending.length ? " primary" : ""), disabled: Boolean(running) || !st || !st.supported }, icon("download"), t("sysup.install"));
    const rebootBtn = h("button", { type: "button", class: "btn" + (st && st.reboot_required ? " danger" : "") }, icon("power"), t("sysup.rebootNow"));
    const cancelBtn = st && !zero(st.reboot_scheduled) ? h("button", { type: "button", class: "btn" }, icon("x"), t("sysup.rebootCancel")) : null;
    if (running === "check") checkBtn.classList.add("busy");
    if (running === "upgrade") installBtn.classList.add("busy");
    checkBtn.addEventListener("click", async () => {
      try { await api.post("/system/os-updates/check"); toast(t("sysup.checking"), "ok"); refresh(); } catch (e) { toastError(e); }
    });
    installBtn.addEventListener("click", async () => {
      const n = st ? st.pending.length : 0;
      const sec = (res.settings || {}).security;
      if (!(await confirm({ title: t("sysup.installQ", { n }), body: t(sec ? "sysup.installBodySec" : "sysup.installBody"), confirmLabel: t("sysup.install") }))) return;
      try { await api.post("/system/os-updates/install", {}); toast(t("sysup.installing"), "ok"); refresh(); } catch (e) { toastError(e); }
    });
    rebootBtn.addEventListener("click", async () => {
      if (!(await confirm({ title: t("sysup.rebootQ"), body: t("sysup.rebootBody"), confirmLabel: t("sysup.rebootNow"), danger: true }))) return;
      try { await api.post("/system/os-updates/reboot", { minutes: 1 }); toast(t("sysup.rebooting"), "ok"); refresh(); } catch (e) { toastError(e); }
    });
    if (cancelBtn) cancelBtn.addEventListener("click", async () => {
      try { await api.post("/system/os-updates/reboot", { cancel: true }); toast(t("sysup.rebootCancelled"), "ok"); refresh(); } catch (e) { toastError(e); }
    });

    clear(el).append(cardHead(t("sysup.title"), t("sysup.hint")));
    if (!st) {
      el.append(h("p", { class: "sys-none" }, icon("info", { size: 16 }), running ? t("sysup.firstCheck") : (res.check_error ? t("sysup.noHelper", { error: res.check_error }) : t("sysup.never"))));
      el.append(h("div", { class: "form-actions" }, checkBtn));
    } else {
      el.append(...[
        h("p", { class: "small muted sysup-line" }, [st.distro, st.kernel ? t("sysup.kernel", { v: st.kernel }) : "", t("sysup.checkedAt", { ago: fmtAgo(st.checked, t) })].filter(Boolean).join(" · "),
          st.kernel_newest && st.kernel && st.kernel_newest !== st.kernel ? h("span", { class: "level-warn" }, " · " + t("sysup.kernelWaits", { v: st.kernel_newest })) : null),
        running ? h("p", { class: "small" }, h("span", { class: "badge" }, t(running === "upgrade" ? "sysup.runningUpgrade" : "sysup.runningCheck"))) : null,
        !st.supported ? h("p", { class: "small level-warn" }, icon("alert", { size: 14 }), " ", st.reason || "") : null,
        st.refresh_error ? h("p", { class: "small level-warn" }, icon("alert", { size: 14 }), " ", t("sysup.refreshError", { error: st.refresh_error })) : null,
        res.check_error ? h("p", { class: "small level-warn" }, icon("alert", { size: 14 }), " ", t("sysup.checkError", { error: res.check_error })) : null,
        facts(st, res),
        h("div", { class: "form-actions" }, installBtn, checkBtn, rebootBtn, cancelBtn),
        pendingFold(st),
        historyFold(st),
        restartsFold(st, res),
        lastRunFold(res)].filter(Boolean));
    }
    if (!settingsEl || redrawSettings === true) {
      const open = settingsEl ? settingsEl.open : false;
      settingsEl = settingsFold(res.settings || {});
      settingsEl.open = open;
    }
    el.append(settingsEl);
    clearTimeout(timer);
    if (running) timer = setTimeout(refresh, 5000);
  }

  refresh(true);
  subs.push(onEvent("sysupdate.", () => refresh()));
  return { el, destroy() { clearTimeout(timer); subs.forEach((u) => u()); } };
}
