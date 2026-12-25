// AI apps outside the house (agents.external): the MCP server and the
// sign-in their connectors go through. Its own card because it opens a
// door, and the address to give the app is the one thing the operator
// needs from it. Always this node's ({ node: "" }): the address is this
// page's, and the server reaches the other nodes through the network.

import { h, clear, copy } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api } from "../lib/api.js";
import { notice, load } from "../components/page.js";
import { toggle } from "../components/dialog.js";
import { toast, toastError } from "../components/toast.js";
import { icon } from "../lib/icons.js";
import { cardHead } from "./settings-kit.js";

export function externalAICard() {
  const el = h("div", { class: "card set-card" });
  async function render() {
    const [s, key] = await Promise.all([
      api.get("/settings", { node: "" }),
      api.get("/inbound/panel-key", { node: "" }).catch(() => ({ on: false })),
    ]);
    const on = !!(s.agents && s.agents.external);
    const sw = toggle(t("externalAI.allow"), { checked: on });
    sw.input.addEventListener("change", async () => {
      sw.input.disabled = true;
      try {
        // Read again before writing: another card may have saved since.
        const cur = await api.get("/settings", { node: "" });
        await api.put("/settings", { ...cur, agents: { ...(cur.agents || {}), external: sw.input.checked } }, { node: "" });
        toast(sw.input.checked ? t("externalAI.opened") : t("externalAI.closed"), "ok");
        load(el, render);
      } catch (e) { sw.input.disabled = false; sw.input.checked = !sw.input.checked; toastError(e); }
    });
    const body = [sw.el];
    if (on) {
      const addr = key.on ? `${location.origin}/k/${t("externalAI.keyHere")}/api/v1/mcp` : `${location.origin}/api/v1/mcp`;
      const box = h("input", { type: "text", class: "mono", readonly: true, value: addr });
      const cp = h("button", { type: "button", class: "btn sm" }, icon("copy"), t("common.copy"));
      cp.addEventListener("click", async () => {
        if (await copy(addr)) { toast(t("common.copied"), "ok"); return; }
        box.select();
        toast(t("common.copyFailed"), "bad");
      });
      body.push(
        h("p", { class: "small" }, t("externalAI.address")),
        h("div", { class: "row" }, box, cp),
        key.on ? notice("info", t("externalAI.withKey")) : null,
        h("p", { class: "small" }, t("externalAI.claudeApp")),
        h("p", { class: "small" }, t("externalAI.cli")),
        h("p", { class: "hint" }, t("externalAI.revoke")),
      );
    }
    clear(el).append(cardHead(t("externalAI.title"), t("externalAI.hint")), ...body.filter(Boolean));
    return null;
  }
  load(el, render);
  return el;
}
