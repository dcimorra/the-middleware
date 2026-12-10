// The sites a conversation of several works on, changed while it is under
// way: from its chat (the «Añadir» chip and the menu) and from the sites
// page, where the groups are listed and where the operator looked for it
// first. One dialog for both, so the two cannot drift apart.

import { h, clear } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { store } from "../lib/store.js";
import { can } from "../lib/access.js";
import { icon } from "../lib/icons.js";
import { open, checkbox } from "./dialog.js";
import { toast } from "./toast.js";

// editChatSites asks which sites of this node the conversation id kept in
// domain works on beside it (sites, as it has them now) and saves them.
// The site it is kept in stays, greyed. It answers the new list, or null
// when nothing changed.
export async function editChatSites({ domain, id, sites, running }) {
  const chosen = [...(sites || [])];
  const all = store.siteList().filter((x) => x.domain !== domain && can(x.domain, "agents") && !x.unreachable);
  const filterIn = h("input", { type: "search", placeholder: t("multi.filter"), "aria-label": t("multi.filter"), autocomplete: "off" });
  const picks = h("div", { class: "multi-picks", role: "group", "aria-label": t("multi.sites") });
  const counter = h("span", { class: "small muted multi-count", role: "status" });
  const count = () => { counter.textContent = t(chosen.length + 1 === 1 ? "multi.chosenOne" : "multi.chosen", { n: chosen.length + 1 }); };
  const home = checkbox(domain, { checked: true });
  home.input.disabled = true;
  home.el.classList.add("multi-pick", "home");
  home.el.append(h("span", { class: "badge", title: t("chat.keptHere") }, t("chat.keptHereShort")));
  const paint = () => {
    const q = filterIn.value.trim().toLowerCase();
    const shown = all.filter((x) => !q || x.domain.includes(q) || ((x.manifest || {}).title || "").toLowerCase().includes(q));
    clear(picks).append(home.el);
    if (!all.length) { picks.append(h("p", { class: "small muted" }, t("multi.noSites"))); return; }
    for (const x of shown) {
      const box = checkbox(x.domain, { checked: chosen.includes(x.domain) });
      box.el.classList.add("multi-pick");
      const ttl = (x.manifest || {}).title;
      if (ttl && ttl !== x.domain) box.el.append(h("span", { class: "small muted multi-pick-title" }, ttl));
      box.input.addEventListener("change", () => {
        const i = chosen.indexOf(x.domain);
        if (box.input.checked && i < 0) chosen.push(x.domain);
        if (!box.input.checked && i >= 0) chosen.splice(i, 1);
        count();
      });
      picks.append(box.el);
    }
  };
  filterIn.addEventListener("input", paint);
  paint();
  count();
  let saved = null;
  const ok = await open({
    title: t("chat.editSitesTitle"),
    wide: true,
    body: [
      h("p", { class: "dim" }, t("chat.editSitesBody", { site: domain })),
      h("div", { class: "field" }, h("div", { class: "multi-picks-head" }, h("label", null, t("multi.sites")), counter), filterIn, picks),
      running ? h("p", { class: "notice" }, icon("info", { size: 16 }), h("span", null, t("chat.editSitesRunning"))) : null,
    ].filter(Boolean),
    buttons: [{ label: t("common.cancel"), value: null }, { label: t("common.save"), submit: true, primary: true }],
    onSubmit: async () => {
      const r = await api.put(`/sites/${enc(domain)}/chats/${enc(id)}/sites`, { sites: chosen });
      saved = (r && r.sites) || chosen;
      return true;
    },
  });
  if (!ok || !saved) return null;
  toast(t("chat.sitesSaved"), "ok");
  return saved;
}
