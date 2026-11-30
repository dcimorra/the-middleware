// The hops in front of this node that are believed about who the visitor
// is (settings.proxies, internal/edge): Cloudflare's ranges, unless
// switched off, and the operator's own (a load balancer, another CDN, a
// proxy on another machine). Cloudflare was the only one until it became
// optional; behind anything else every visitor was the proxy's address,
// and every rule by address or country judged the proxy.

import { h, clear } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api } from "../lib/api.js";
import { load } from "../components/page.js";
import { field, toggle } from "../components/dialog.js";
import { saveBar } from "./settings-kit.js";

export function proxiesCard() {
  const el = h("div", { class: "card" });

  async function render() {
    const s = await api.get("/settings");
    const conf = s.proxies || {};
    const cf = toggle(t("proxies.cloudflare"), { checked: !conf.no_cloudflare });
    const ranges = h("textarea", { rows: 3, class: "mono", spellcheck: "false", placeholder: "203.0.113.0/24\n2001:db8::10" });
    ranges.value = (conf.ranges || []).join("\n");
    const save = h("button", { type: "submit", class: "btn" }, t("common.save"));
    const err = h("div", { class: "error-box", hidden: true });
    const bar = saveBar(save);
    const form = h("form", { novalidate: true },
      h("div", { class: "field" }, cf.el, h("div", { class: "hint" }, t("proxies.cloudflareHint"))),
      field(t("proxies.ranges"), ranges, t("proxies.rangesHint")),
      err,
      bar.el);
    bar.watch(form);
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      err.hidden = true;
      save.classList.add("busy");
      try {
        const cur = await api.get("/settings");
        const list = ranges.value.split(/[\s,]+/).map((x) => x.trim()).filter(Boolean);
        const next = { ...(cur.proxies || {}), ranges: list };
        if (cf.input.checked) delete next.no_cloudflare; else next.no_cloudflare = true;
        await api.put("/settings", { ...cur, proxies: next });
        bar.saved(t("settings.inForce"));
      } catch (ex) { err.textContent = ex.message; err.hidden = false; }
      finally { save.classList.remove("busy"); }
    });
    clear(el).append(h("h2", null, t("proxies.title")), h("p", { class: "np-lead" }, t("proxies.hint")), form);
  }

  load(el, render);
  return el;
}
