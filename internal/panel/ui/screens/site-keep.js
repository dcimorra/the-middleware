// Whether the house may switch a site off on its own, and what it says
// when it did. The guard stops a site on an intrusion; an operator who
// found a site stopped only by visiting it (29 November 2026) learned
// both that the stop is silent on the page and that for some sites a
// stop costs more than a second attempt would. So the site's page says
// who stopped it, when and why, with Start beside it, and the owner can
// mark a site never to be stopped (manifest keep_running): the guard then
// kills what it found and the site goes on serving.

import { h, fmtTime } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { store } from "../lib/store.js";
import { notice } from "../components/page.js";
import { icon } from "../lib/icons.js";
import { toggle } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";

// stoppedByNotice is the line at the top of a site the house stopped,
// or null. start is the page's own Start, so the toast and the reload
// are the ones every other start has.
export function stoppedByNotice(m, start) {
  const by = m.disabled && m.stopped_by;
  if (!by) return null;
  return notice("bad",
    h("strong", null, t("keep.stoppedTitle")), " ",
    t("keep.stoppedBody", { when: fmtTime(by.at), reason: by.reason || by.rule || "—" }),
    h("div", { class: "actions keep-actions" },
      h("button", { type: "button", class: "btn primary sm", onclick: start }, icon("play"), t("site.start")),
      h("a", { class: "btn sm", href: "#/guard" }, icon("eye"), t("keep.seeIncident"))));
}

// keepRunningCard is the owner's switch.
export function keepRunningCard(domain, m) {
  const sw = toggle(t("keep.on"), { checked: Boolean(m.keep_running) });
  sw.input.addEventListener("change", async () => {
    sw.input.disabled = true;
    try {
      const site = await api.patch(`/sites/${enc(domain)}/manifest`, { keep_running: sw.input.checked ? true : null });
      if (site) store.putSite(site);
      toast(sw.input.checked ? t("keep.turnedOn") : t("keep.turnedOff"), "ok");
    } catch (e) { sw.input.checked = !sw.input.checked; toastError(e); }
    sw.input.disabled = false;
  });
  return h("section", { class: "card site-section" },
    h("div", { class: "log-bar" }, h("h2", { class: "grow" }, t("keep.title")), sw.el),
    h("p", { class: "small muted" }, t("keep.hint")));
}
