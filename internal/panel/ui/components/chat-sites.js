// The sites a conversation of several works on: picked when it is made
// (the sites page) and changed while it is under way (its chat, the «Añadir»
// chip and the menu, and the pencil on the sites page). One picker for all
// of them, so they cannot drift apart.
//
// Sites of other nodes of the network can be picked too. A turn cannot open
// a folder of another machine, so those are not shared into the
// conversation's jail: each of those nodes keeps a companion conversation
// of its own sites, which this one's agent hands work to and waits for.

import { h, clear } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { store } from "../lib/store.js";
import { can } from "../lib/access.js";
import { icon } from "../lib/icons.js";
import { currentNode } from "../lib/node.js";
import { open, checkbox } from "./dialog.js";
import { toast } from "./toast.js";
import { loading } from "./page.js";

// meshNodes is this node and the others of its network, each with its id
// as the network knows it (abs, what a conversation's remote groups name)
// and as this panel calls it (rel: "" for this node).
export function meshNodes() {
  const n = store.get("nodes");
  if (!n || !n.self) return [{ abs: "", rel: "", name: "", self: true }];
  return [{ abs: n.self.id, rel: "", name: n.self.name, self: true },
    ...(n.members || []).map((m) => ({ abs: m.id, rel: m.id, name: m.name }))];
}

// relNode is how this panel calls the node a conversation's group names.
export function relNode(abs) {
  const n = store.get("nodes");
  return !abs || (n && n.self && n.self.id === abs) ? "" : abs;
}

// absNode is how the network calls a node this panel calls rel.
export function absNode(rel) {
  const n = store.get("nodes");
  return rel ? rel : (n && n.self && n.self.id) || "";
}

const nodeName = (rel) => (meshNodes().find((x) => x.rel === rel) || {}).name || rel;

async function sitesOf(rel) {
  const all = rel === currentNode() ? store.siteList() : await api.at(rel).get("/sites");
  // Only the sites whose agents this account may talk to.
  return all.filter((x) => (rel !== currentNode() || can(x.domain, "agents")) && !x.unreachable)
    .sort((a, b) => a.domain.localeCompare(b.domain));
}

// sitePicker draws the sites of every node to tick, grouped by node when
// there are more than one. home ({rel, domain}) is shown ticked and fixed.
// chosen holds {rel, domain}; change is called after every tick.
export function sitePicker({ home, chosen, change, parked }) {
  const nodes = meshNodes();
  const many = nodes.length > 1;
  const filterIn = h("input", { type: "search", placeholder: t("multi.filter"), "aria-label": t("multi.filter"), autocomplete: "off" });
  const picks = h("div", { class: "multi-picks" + (many ? " by-node" : ""), role: "group", "aria-label": t("multi.sites") });
  const counter = h("span", { class: "small muted multi-count", role: "status" });
  const lists = new Map();
  const has = (rel, d) => chosen.some((c) => c.rel === rel && c.domain === d);
  const count = () => {
    const n = chosen.length + (home ? 1 : 0);
    counter.textContent = n ? t(n === 1 ? "multi.chosenOne" : "multi.chosen", { n }) : "";
  };
  const paint = () => {
    clear(picks);
    const q = filterIn.value.trim().toLowerCase();
    let any = false;
    for (const node of nodes) {
      const got = lists.get(node.rel);
      if (many) {
        const n = chosen.filter((c) => c.rel === node.rel).length + (home && home.rel === node.rel ? 1 : 0);
        picks.append(h("div", { class: "multi-node" }, icon("server", { size: 14 }),
          h("span", null, node.self ? t("nodes.thisOne", { name: node.name }) : node.name),
          n ? h("span", { class: "badge" }, String(n)) : null));
      }
      if (got === undefined) { picks.append(h("div", { class: "multi-node-note" }, loading())); continue; }
      if (got instanceof Error) { picks.append(h("p", { class: "small muted multi-node-note" }, icon("alert", { size: 14 }), " ", got.message)); continue; }
      const shown = got.filter((x) => !q || x.domain.includes(q) || ((x.manifest || {}).title || "").toLowerCase().includes(q));
      if (!got.length) { picks.append(h("p", { class: "small muted multi-node-note" }, t("multi.noSites"))); continue; }
      for (const x of shown) {
        any = true;
        const isHome = home && home.rel === node.rel && home.domain === x.domain;
        const box = checkbox(x.domain, { checked: isHome || has(node.rel, x.domain) });
        box.el.classList.add("multi-pick");
        const ttl = (x.manifest || {}).title;
        if (ttl && ttl !== x.domain) box.el.append(h("span", { class: "small muted multi-pick-title" }, ttl));
        if (isHome) {
          box.input.disabled = true;
          box.el.classList.add("home");
          box.el.append(h("span", { class: "badge", title: t("chat.keptHere") }, t("chat.keptHereShort")));
        } else if (parked && parked(x)) box.el.append(h("span", { class: "badge" }, t("multi.stopped")));
        box.input.addEventListener("change", () => {
          const i = chosen.findIndex((c) => c.rel === node.rel && c.domain === x.domain);
          if (box.input.checked && i < 0) chosen.push({ rel: node.rel, domain: x.domain });
          if (!box.input.checked && i >= 0) chosen.splice(i, 1);
          count();
          if (many) paint();
          if (change) change();
        });
        picks.append(box.el);
      }
    }
    if (q && !any) picks.append(h("p", { class: "small muted multi-node-note" }, t("sites.noMatch")));
  };
  filterIn.addEventListener("input", paint);
  // Every node at once: a slow or unreachable one shows its own note and
  // does not hold the others back.
  const ready = Promise.all(nodes.map(async (node) => {
    try { lists.set(node.rel, await sitesOf(node.rel)); } catch (e) { lists.set(node.rel, e); }
    paint();
  }));
  paint();
  count();
  const el = h("div", { class: "field" }, h("div", { class: "multi-picks-head" }, h("label", null, t("multi.sites")), counter), filterIn, picks);
  return { el, ready, count };
}

// groupsOf splits what was picked into the sites of the home node (by
// name) and the other nodes' groups, as the house takes them.
export function groupsOf(homeRel, homeDomain, chosen) {
  const sites = [];
  const remote = new Map();
  for (const c of chosen) {
    if (c.rel === homeRel) { if (c.domain !== homeDomain) sites.push(c.domain); continue; }
    const abs = absNode(c.rel);
    if (!remote.has(abs)) remote.set(abs, []);
    remote.get(abs).push(c.domain);
  }
  return { sites, remote: [...remote].map(([node, list]) => ({ node, sites: list })) };
}

// pickedOf is a conversation's sites as the picker holds them; node is
// the panel's name for the node it is kept on.
export function pickedOf(node, sites, remote) {
  const out = (sites || []).map((d) => ({ rel: node, domain: d }));
  for (const g of remote || []) for (const d of g.sites || []) out.push({ rel: relNode(g.node), domain: d });
  return out;
}

// remoteChips are the chips of the sites a conversation has on other
// nodes, each with its node, opening that node's companion conversation.
export function remoteChips(remote, go) {
  const out = [];
  for (const g of remote || []) {
    const name = g.node_name || nodeName(relNode(g.node));
    for (const d of g.sites || []) {
      const chip = h("button", { type: "button", class: "site-chip remote", title: t("chat.onNode", { site: d, node: name }) },
        h("span", null, d), h("span", { class: "chip-node" }, icon("server", { size: 11 }), name));
      chip.addEventListener("click", (e) => {
        e.preventDefault();
        e.stopPropagation();
        go(g, d);
      });
      out.push(chip);
    }
  }
  return out;
}

// editChatSites asks which sites the conversation id kept in domain (on
// this panel's node `node`) works on beside it, of its node and of the
// others, and saves them. It answers {sites, remote}, or null when nothing
// changed.
export async function editChatSites({ domain, id, sites, remote, running, node }) {
  node = node === undefined ? currentNode() : node;
  const chosen = pickedOf(node, sites, remote);
  const picker = sitePicker({ home: { rel: node, domain }, chosen });
  const many = meshNodes().length > 1;
  let saved = null;
  const ok = await open({
    title: t("chat.editSitesTitle"),
    wide: true,
    body: [
      h("p", { class: "dim" }, t(many ? "chat.editSitesBodyNodes" : "chat.editSitesBody", { site: domain })),
      picker.el,
      running ? h("p", { class: "notice" }, icon("info", { size: 16 }), h("span", null, t("chat.editSitesRunning"))) : null,
    ].filter(Boolean),
    buttons: [{ label: t("common.cancel"), value: null }, { label: t("common.save"), submit: true, primary: true }],
    onSubmit: async () => {
      const g = groupsOf(node, domain, chosen);
      const body = { sites: g.sites };
      // Sent when the network is there to take it, or to drop the groups
      // the conversation had: a house of one node refuses it otherwise.
      if (many || (remote || []).length) body.remote = g.remote;
      const r = await api.at(node).put(`/sites/${enc(domain)}/chats/${enc(id)}/sites`, body);
      saved = { sites: (r && r.sites) || g.sites, remote: (r && r.remote) || g.remote };
      return true;
    },
  });
  if (!ok || !saved) return null;
  toast(t("chat.sitesSaved"), "ok");
  return saved;
}
