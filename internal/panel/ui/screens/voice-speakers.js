// The voice module's speakers, on its card: each Echo (or ESPHome voice
// device) that dials this node, whether it is connected, which
// conversation it is talking to, and what can be done to it from here:
// light its ring, have it say something, rename it, remove it. Adding one
// makes its key and shows, once, the two lines its hassmic.conf needs; the
// key is never shown again, so the dialog says so and offers to copy them.

import { h, clear, copy } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { notice } from "../components/page.js";
import { open, confirm, field } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";
import { icon } from "../lib/icons.js";

const BASE = "/modules/voice/devices";

function ago(iso) {
  if (!iso) return "";
  const s = Math.max(0, (Date.now() - new Date(iso).getTime()) / 1000);
  if (s < 90) return t("voice.agoNow");
  if (s < 5400) return t("voice.agoMin", { n: Math.round(s / 60) });
  if (s < 129600) return t("voice.agoHour", { n: Math.round(s / 3600) });
  return t("voice.agoDay", { n: Math.round(s / 86400) });
}

export function voiceSpeakers() {
  const el = h("div", { class: "oc-providers storage-dests voice-speakers" });
  let state = { devices: [] };
  let timer = null;

  async function load() {
    try { state = await api.get(BASE); paint(); }
    catch (e) { clear(el).append(notice("bad", e.message)); }
    // the list says who is connected, so it is looked at again while the
    // card is on screen; once the card is gone the timer stops by itself
    clearTimeout(timer);
    timer = setTimeout(() => { if (el.isConnected) load(); }, 15000);
  }

  function paint() {
    clear(el);
    const add = h("button", { type: "button", class: "btn primary sm" }, icon("plus"), t("voice.add"));
    add.addEventListener("click", addSpeaker);
    el.append(h("div", { class: "storage-head" },
      h("div", null, h("h3", null, t("voice.title")), h("p", { class: "small muted" }, t("voice.sub"))), add));
    if (state.error) el.append(notice("bad", state.error));
    else if (!state.listening) el.append(notice("warn", t("voice.notListening")));
    if (!state.installed) el.append(notice("warn", t("voice.notInstalled")));
    const list = state.devices || [];
    if (!list.length) {
      el.append(h("div", { class: "storage-empty" }, icon("speaker"), h("div", null,
        h("strong", null, t("voice.emptyTitle")), h("p", { class: "small muted" }, t("voice.emptyHint")))));
      return;
    }
    el.append(h("div", { class: "storage-list" }, ...list.map(card)));
  }

  function card(d) {
    const status = d.online
      ? h("span", { class: "badge ok" }, t("voice.online"))
      : d.waiting ? h("span", { class: "badge warn" }, t("voice.waiting"))
        : h("span", { class: "badge" }, t("voice.offline", { when: ago(d.last_seen) }));
    const talking = d.conversation
      ? h("span", { class: "small muted" }, t("voice.talkingTo", { where: d.domain || t("voice.house") }))
      : null;
    const sub = [d.model, d.name, d.id ? d.id.replace(/(..)(?!$)/g, "$1:") : ""].filter(Boolean).join(" · ");

    const ringBtn = h("button", { type: "button", class: "btn sm", disabled: !d.online }, icon("sun"), t("voice.ring"));
    ringBtn.addEventListener("click", () => ring(d));
    const sayBtn = h("button", { type: "button", class: "btn sm", disabled: !d.online }, icon("send"), t("voice.say"));
    sayBtn.addEventListener("click", () => say(d));
    const renameBtn = h("button", { type: "button", class: "btn sm ghost" }, icon("edit"), t("voice.rename"));
    renameBtn.addEventListener("click", () => rename(d));
    const del = h("button", { type: "button", class: "icon-btn sm", title: t("voice.remove"), "aria-label": t("voice.remove") }, icon("trash"));
    del.addEventListener("click", async () => {
      if (!(await confirm({ title: t("voice.removeQ", { name: d.label }), body: t("voice.removeBody"), confirmLabel: t("voice.remove"), danger: true }))) return;
      try { await api.del(`${BASE}/${enc(d.ref)}`); toast(t("voice.removed", { name: d.label }), "ok"); load(); } catch (e) { toastError(e); }
    });
    return h("div", { class: "storage-card" },
      h("div", { class: "storage-card-head" },
        h("span", { class: "storage-icon" }, icon("speaker")),
        h("div", { class: "storage-card-title" },
          h("div", { class: "row-wrap" }, h("strong", null, d.label), status),
          sub ? h("span", { class: "mono small muted storage-where" }, sub) : null,
          talking),
        h("div", { class: "storage-actions" }, ringBtn, sayBtn, renameBtn, del)),
      d.waiting ? h("p", { class: "small muted" }, t("voice.waitingHint")) : null);
  }

  async function addSpeaker() {
    const label = h("input", { type: "text", maxlength: 40, placeholder: t("voice.labelPlaceholder"), autocomplete: "off" });
    let made = null;
    const ok = await open({
      title: t("voice.addTitle"),
      body: [field(t("voice.label"), label, t("voice.labelHint"))],
      buttons: [{ label: t("common.cancel"), value: null }, { label: t("voice.make"), submit: true, primary: true }],
      onSubmit: async () => { made = await api.post(BASE, { label: label.value.trim() }); return true; },
    });
    if (!ok || !made) return;
    load();
    const copyBtn = h("button", { type: "button", class: "btn sm" }, icon("copy"), t("common.copy"));
    copyBtn.addEventListener("click", async () => { toast((await copy(made.conf)) ? t("common.copied") : made.conf, "ok"); });
    await open({
      title: t("voice.madeTitle", { name: made.label }),
      wide: true,
      body: [
        h("p", null, t("voice.madeIntro")),
        h("div", { class: "log-bar" }, h("span", { class: "label" }, icon("key", { size: 14 }), " hassmic.conf"), h("span", { class: "grow" }), copyBtn),
        h("pre", { class: "mono small storage-pubkey" }, made.conf),
        made.server ? null : notice("warn", t("voice.noServer")),
        notice("warn", t("voice.keyOnce")),
        h("p", { class: "small muted" }, t("voice.madeHow")),
      ],
      buttons: [{ label: t("common.close"), value: true, primary: true }],
    });
  }

  async function ring(d) {
    const color = h("input", { type: "color", value: "#3d7cff" });
    const bright = h("input", { type: "range", min: 1, max: 100, value: 70 });
    const effect = h("select", null, h("option", { value: "" }, t("voice.effectNone")));
    try {
      const ents = await api.get(`${BASE}/${enc(d.ref)}/entities`);
      const light = (ents.entities || []).find((e) => e.kind === "light");
      if (!light) { toast(t("voice.noRing"), "bad"); return; }
      for (const e of light.effects || []) effect.append(h("option", { value: e }, e));
    } catch (e) { toastError(e); return; }
    const send = (body) => api.post(`${BASE}/${enc(d.ref)}/ring`, body);
    const off = h("button", { type: "button", class: "btn ghost" }, icon("power"), t("voice.ringOff"));
    off.addEventListener("click", async () => { try { await send({ on: false }); toast(t("voice.ringIsOff"), "ok"); } catch (e) { toastError(e); } });
    await open({
      title: t("voice.ringTitle", { name: d.label }),
      body: [
        field(t("voice.color"), color),
        field(t("voice.brightness"), bright),
        field(t("voice.effect"), effect, t("voice.effectHint")),
        h("div", { class: "form-actions" }, off),
      ],
      buttons: [{ label: t("common.close"), value: null }, { label: t("voice.light"), submit: true, primary: true }],
      onSubmit: async () => {
        const hex = color.value.replace("#", "");
        const rgb = [0, 2, 4].map((i) => parseInt(hex.slice(i, i + 2), 16));
        const body = { on: true, rgb, brightness: Number(bright.value) / 100 };
        if (effect.value) body.effect = effect.value;
        await send(body);
        toast(t("voice.ringIsOn"), "ok");
        return false; // stays open, to try another colour
      },
    });
  }

  async function say(d) {
    const text = h("textarea", { rows: 3, maxlength: 2000, placeholder: t("voice.sayPlaceholder") });
    const ok = await open({
      title: t("voice.sayTitle", { name: d.label }),
      body: [field(t("voice.sayText"), text)],
      buttons: [{ label: t("common.cancel"), value: null }, { label: t("voice.say"), submit: true, primary: true }],
      onSubmit: async (_f, showError) => {
        if (!text.value.trim()) { showError(t("voice.sayEmpty")); return false; }
        await api.post(`${BASE}/${enc(d.ref)}/say`, { text: text.value.trim() });
        return true;
      },
    });
    if (ok) toast(t("voice.said"), "ok");
  }

  async function rename(d) {
    const label = h("input", { type: "text", maxlength: 40, value: d.label });
    const ok = await open({
      title: t("voice.renameTitle"),
      body: [field(t("voice.label"), label)],
      buttons: [{ label: t("common.cancel"), value: null }, { label: t("common.save"), submit: true, primary: true }],
      onSubmit: async () => { await api.put(`${BASE}/${enc(d.ref)}`, { label: label.value.trim() }); return true; },
    });
    if (ok) load();
  }

  load();
  return el;
}
