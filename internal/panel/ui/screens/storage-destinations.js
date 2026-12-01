// The storage module's destinations, on its card: each place outside the
// node where a site's backups can go (a storage box, an FTP account, a
// bucket…), what it is, its SSH key to install when it has one, and a
// test that writes, reads back and deletes a file for real. Adding one is
// a form shaped by its protocol: an S3 bucket asks for a bucket and keys,
// an SMB share for its share, an SFTP box for nothing secret (the house
// makes the key).

import { h, clear, copy } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { notice } from "../components/page.js";
import { open, confirm, field, checkbox } from "../components/dialog.js";
import { checklist } from "../components/checklist.js";
import { toast, toastError } from "../components/toast.js";
import { icon } from "../lib/icons.js";

const BASE = "/modules/storage/destinations";
const SSH = new Set(["sftp", "scp", "rsync"]);

export function storageDestinations() {
  const el = h("div", { class: "oc-providers storage-dests" });
  let state = { destinations: [], protocols: [], ports: {} };

  async function load() {
    try { state = await api.get(BASE); paint(); }
    catch (e) { clear(el).append(notice("bad", e.message)); }
  }

  function paint() {
    clear(el);
    const add = h("button", { type: "button", class: "btn primary sm" }, icon("plus"), t("storage.add"));
    add.addEventListener("click", () => edit(null));
    el.append(h("div", { class: "storage-head" },
      h("div", null, h("h3", null, t("storage.title")), h("p", { class: "small muted" }, t("storage.sub"))), add));
    const list = state.destinations || [];
    if (!list.length) {
      el.append(h("div", { class: "storage-empty" }, icon("drive"), h("div", null,
        h("strong", null, t("storage.emptyTitle")), h("p", { class: "small muted" }, t("storage.emptyHint")))));
      return;
    }
    el.append(h("div", { class: "storage-list" }, ...list.map(card)));
  }

  function where(d) {
    if (d.protocol === "s3") return `${d.bucket} @ ${d.host}${d.port ? ":" + d.port : ""}${d.path ? " / " + d.path : ""}`;
    const host = d.host + (d.port ? ":" + d.port : "");
    const user = d.user ? d.user + "@" : "";
    const share = d.protocol === "smb" ? "/" + d.share : "";
    return `${user}${host}${share}${d.path ? (d.path.startsWith("/") ? "" : "/") + d.path : ""}`;
  }

  function card(d) {
    const lines = checklist();
    const test = h("button", { type: "button", class: "btn sm" }, icon("play"), t("storage.test"));
    test.addEventListener("click", async () => {
      test.classList.add("busy");
      lines.set([{ state: "pending", text: t("storage.testing") }]);
      try {
        const r = await api.post(`${BASE}/${enc(d.name)}/test`, {});
        lines.set(r.lines);
        toast(r.ok ? t("storage.testOk", { name: d.name }) : t("storage.testFailed", { name: d.name }), r.ok ? "ok" : "bad");
      } catch (e) { lines.set([{ ok: false, text: e.message }]); }
      finally { test.classList.remove("busy"); }
    });
    const editBtn = h("button", { type: "button", class: "btn sm ghost" }, icon("edit"), t("storage.edit"));
    editBtn.addEventListener("click", () => edit(d));
    const del = h("button", { type: "button", class: "icon-btn sm", title: t("storage.remove"), "aria-label": t("storage.remove") }, icon("trash"));
    del.addEventListener("click", async () => {
      if (!(await confirm({ title: t("storage.removeQ", { name: d.name }), body: t("storage.removeBody"), confirmLabel: t("storage.remove"), danger: true }))) return;
      try { await api.del(`${BASE}/${enc(d.name)}`); toast(t("storage.removed", { name: d.name }), "ok"); load(); } catch (e) { toastError(e); }
    });
    return h("div", { class: "storage-card" },
      h("div", { class: "storage-card-head" },
        h("span", { class: "storage-icon" }, icon("drive")),
        h("div", { class: "storage-card-title" },
          h("div", { class: "row-wrap" }, h("strong", null, d.name), h("span", { class: "badge info" }, t("storage.protocol." + d.protocol))),
          h("span", { class: "mono small muted storage-where" }, where(d)),
          d.note ? h("span", { class: "small muted" }, d.note) : null),
        h("div", { class: "storage-actions" }, test, editBtn, del)),
      SSH.has(d.protocol) ? keyBlock(d) : null,
      lines.el);
  }

  // The SSH protocols sign in with a key the house made for this
  // destination: its public half is what the server must be given.
  function keyBlock(d) {
    const box = h("div", { class: "storage-key" });
    if (!d.public_key) {
      box.append(notice("warn", t("storage.noKey")));
      return box;
    }
    const copyBtn = h("button", { type: "button", class: "btn sm" }, icon("copy"), t("common.copy"));
    copyBtn.addEventListener("click", async () => { toast((await copy(d.public_key)) ? t("common.copied") : d.public_key, "ok"); });
    const fresh = h("button", { type: "button", class: "btn sm ghost" }, icon("refresh"), t("storage.newKey"));
    fresh.addEventListener("click", async () => {
      if (!(await confirm({ title: t("storage.newKeyQ"), body: t("storage.newKeyBody"), confirmLabel: t("storage.newKey"), danger: true }))) return;
      try { await api.post(`${BASE}/${enc(d.name)}/key`, {}); toast(t("storage.keyChanged"), "ok"); load(); } catch (e) { toastError(e); }
    });
    const own = h("button", { type: "button", class: "btn sm ghost" }, icon("key"), t("storage.ownKey"));
    own.addEventListener("click", async () => {
      const area = h("textarea", { class: "mono", rows: 8, placeholder: "-----BEGIN OPENSSH PRIVATE KEY-----", spellcheck: "false" });
      const ok = await open({
        title: t("storage.ownKeyTitle", { name: d.name }),
        body: [field(t("storage.privateKey"), area, t("storage.privateKeyHint"))],
        buttons: [{ label: t("common.cancel"), value: null }, { label: t("common.save"), submit: true, primary: true }],
        onSubmit: async (_f, showError) => {
          if (!area.value.trim()) { showError(t("storage.privateKeyEmpty")); return false; }
          await api.post(`${BASE}/${enc(d.name)}/key`, { private: area.value });
          return true;
        },
      });
      if (ok) { toast(t("storage.keyChanged"), "ok"); load(); }
    });
    box.append(
      h("div", { class: "log-bar" }, h("span", { class: "label" }, icon("key", { size: 14 }), " ", t("storage.publicKey")), h("span", { class: "grow" }), copyBtn, own, fresh),
      h("pre", { class: "mono small storage-pubkey" }, d.public_key),
      h("p", { class: "small muted" }, t("storage.keyHint")));
    return box;
  }

  async function edit(d) {
    const cur = d || {};
    const protocols = state.protocols && state.protocols.length ? state.protocols : ["sftp", "scp", "rsync", "ftp", "ftps", "ftps-implicit", "webdav", "smb", "s3"];
    const name = h("input", { type: "text", class: "mono", value: cur.name || "", readOnly: Boolean(d), maxlength: 32, placeholder: "box", autocomplete: "off" });
    const protocol = h("select", null, ...protocols.map((p) => h("option", { value: p }, t("storage.protocol." + p))));
    protocol.value = cur.protocol || "sftp";
    const host = h("input", { type: "text", class: "mono", value: cur.host || "", autocomplete: "off" });
    const port = h("input", { type: "number", min: 1, max: 65535, value: cur.port || "" });
    const user = h("input", { type: "text", class: "mono", value: cur.user || "", autocomplete: "off" });
    const pass = h("input", { type: "password", class: "mono", autocomplete: "new-password", placeholder: cur.has_password ? t("storage.passwordKept") : "" });
    const path = h("input", { type: "text", class: "mono", value: cur.path || "", placeholder: "backups" });
    const share = h("input", { type: "text", class: "mono", value: cur.share || "", placeholder: "backup" });
    const domain = h("input", { type: "text", class: "mono", value: cur.domain || "", placeholder: "WORKGROUP" });
    const bucket = h("input", { type: "text", class: "mono", value: cur.bucket || "" });
    const region = h("input", { type: "text", class: "mono", value: cur.region || "", placeholder: "us-east-1" });
    const pathStyle = checkbox(t("storage.pathStyle"), { checked: d ? Boolean(cur.path_style) : true });
    const plain = checkbox(t("storage.http"), { checked: Boolean(cur.http) });
    const note = h("input", { type: "text", value: cur.note || "", maxlength: 200 });

    const fUser = field(t("storage.user"), user);
    const fPass = field(t("storage.password"), pass);
    const fShare = field(t("storage.share"), share, t("storage.shareHint"));
    const fDomain = field(t("storage.domain"), domain, t("storage.domainHint"));
    const fBucket = field(t("storage.bucket"), bucket);
    const fRegion = field(t("storage.region"), region, t("storage.regionHint"));
    const fHost = field(t("storage.host"), host);
    const fPort = field(t("storage.port"), port);
    const sshNote = h("p", { class: "small muted" }, t("storage.sshNote"));
    const sync = () => {
      const p = protocol.value;
      const s3 = p === "s3";
      fShare.hidden = fDomain.hidden = p !== "smb";
      fBucket.hidden = fRegion.hidden = pathStyle.el.hidden = !s3;
      plain.el.hidden = !(s3 || p === "webdav");
      fPass.hidden = SSH.has(p);
      sshNote.hidden = !SSH.has(p);
      // The words change with the protocol: an S3 user is an access key.
      fUser.querySelector("label").textContent = t(s3 ? "storage.accessKey" : "storage.user");
      fPass.querySelector("label").textContent = t(s3 ? "storage.secretKey" : "storage.password");
      fHost.querySelector("label").textContent = t(s3 ? "storage.endpoint" : "storage.host");
      const hint = fHost.querySelector(".hint");
      if (hint) hint.textContent = t(s3 ? "storage.endpointHint" : "storage.hostHint");
      port.placeholder = String((state.ports || {})[p] || "");
      const ph = fPort.querySelector(".hint");
      if (ph) ph.textContent = t("storage.portHint", { port: (state.ports || {})[p] || "" });
    };
    protocol.addEventListener("change", sync);
    const body = [
      field(t("storage.name"), name, d ? null : t("storage.nameHint")),
      field(t("storage.protocolLabel"), protocol, t("storage.protocolHint")),
      fHost, fPort, fBucket, fRegion, pathStyle.el, fShare, fDomain, fUser, fPass, sshNote,
      field(t("storage.path"), path, t("storage.pathHint")),
      plain.el,
      field(t("storage.note"), note),
    ];
    // The hints the host and port fields change with the protocol.
    fHost.append(h("div", { class: "hint" }));
    fPort.append(h("div", { class: "hint" }));
    sync();
    const saved = await open({
      title: d ? t("storage.editTitle", { name: d.name }) : t("storage.addTitle"),
      wide: true,
      body,
      buttons: [{ label: t("common.cancel"), value: null }, { label: t("storage.saveAndTest"), submit: true, primary: true }],
      onSubmit: async (_f, showError) => {
        const n = name.value.trim();
        if (!/^[a-z0-9][a-z0-9-]{0,31}$/.test(n)) { showError(t("storage.badName")); return false; }
        if (!d && (state.destinations || []).some((x) => x.name === n)) { showError(t("storage.taken", { name: n })); return false; }
        const p = protocol.value;
        const out = { protocol: p, host: host.value.trim(), path: path.value.trim(), note: note.value.trim() };
        if (port.value) out.port = Number(port.value);
        if (user.value.trim()) out.user = user.value.trim();
        if (!SSH.has(p) && pass.value) out.password = pass.value;
        if (p === "smb") { out.share = share.value.trim(); if (domain.value.trim()) out.domain = domain.value.trim(); }
        if (p === "s3") { out.bucket = bucket.value.trim(); if (region.value.trim()) out.region = region.value.trim(); out.path_style = pathStyle.input.checked; }
        if ((p === "s3" || p === "webdav") && plain.input.checked) out.http = true;
        return api.put(`${BASE}/${enc(n)}`, out);
      },
    });
    if (!saved) return;
    toast(t("storage.saved", { name: saved.name }), "ok");
    await load();
    // An SSH destination cannot be tested before its key is on the
    // server: the card shows the key; the others are tested at once.
    if (!SSH.has(saved.protocol)) {
      const btn = el.querySelectorAll(".storage-card")[(state.destinations || []).findIndex((x) => x.name === saved.name)];
      const test = btn && btn.querySelector(".storage-actions .btn");
      if (test) test.click();
    }
  }

  load();
  return el;
}
