// A site's export and its import on another node (internal/bundle, and
// exports.go in the API). The export is a .tar.gz the browser downloads
// from the site's menu; the import, on the sites page, uploads one in
// pieces (a proxy in front of the panel may take at most 100 MB a
// request), shows what it holds, and makes it a test copy under a name
// of its own. «Copy to another node» does both at once: the site's node
// streams its export to the other one over the network.

import { h, clear, append, fmtBytes, fmtTime } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, enc } from "../lib/api.js";
import { store } from "../lib/store.js";
import { navigate } from "../lib/router.js";
import { notice } from "../components/page.js";
import { open, field, checkbox } from "../components/dialog.js";
import { currentNode, setCurrentNode } from "../lib/node.js";

// PIECE is the size of each upload request: well under the 100 MB a
// proxy in front of the panel may allow, large enough to go fast.
const PIECE = 32 << 20;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// nodeKey is how the API client names a node: "" is the panel's own.
function nodeKey(id) {
  const n = store.get("nodes");
  return n && n.self && n.self.id === id ? "" : id || "";
}

// The nodes a site can be imported on, the panel's own first.
function importNodes() {
  const n = store.get("nodes");
  if (!n || !(n.members || []).length) return [];
  return [{ id: "", name: n.self.name }, ...n.members.filter((x) => x.online !== false && !x.removed)];
}

function bar() {
  const fill = h("span");
  const el = h("div", { class: "import-progress", role: "progressbar", "aria-valuemin": "0", "aria-valuemax": "100" }, fill);
  return { el, set: (p) => { fill.style.width = Math.max(0, Math.min(100, p)) + "%"; el.setAttribute("aria-valuenow", String(Math.round(p))); } };
}

// headerView is what an export holds, before anything is made of it.
function headerView(hd) {
  const items = [
    h("li", null, t("export.of", { domain: hd.domain, node: hd.node || "?" }), " · ", fmtTime(hd.created)),
  ];
  if (hd.repository) items.push(h("li", null, t("export.repo", { repo: hd.repository, branch: hd.branch || "main" }), hd.commit ? h("code", { class: "small" }, " " + hd.commit.slice(0, 8)) : null));
  else items.push(h("li", null, t("export.noRepo")));
  const bs = hd.backups || [];
  if (bs.length) {
    items.push(h("li", null, t("export.backups"), h("ul", null, ...bs.map((b) => h("li", null,
      h("code", null, b.name), " ", b.engine ? h("span", { class: "badge" }, b.engine) : null, " ",
      t("export.copies", { n: b.copies, size: fmtBytes(b.bytes || 0) }),
      b.newest ? h("span", { class: "small muted" }, " · " + t("export.newest", { when: fmtTime(b.newest) })) : null)))));
  } else items.push(h("li", null, t("export.noBackups")));
  if ((hd.tasks || []).length) items.push(h("li", null, t("export.tasks", { tasks: hd.tasks.join(", ") })));
  if ((hd.install || []).length) items.push(h("li", null, t("export.install", { dirs: hd.install.map((d) => (d === "." ? "/" : d + "/")).join(", ") })));
  const out = [h("ul", { class: "plan-list" }, ...items)];
  for (const n of hd.notes || []) out.push(notice("warn", n));
  return h("div", { class: "stack-sm" }, ...out);
}

const STEPS = ["unpack", "install", "place", "deploy", "done"];

// follow polls an import on node until it ends, showing its step in el,
// and resolves with how it ended.
async function follow(node, id, el) {
  const line = h("p", { class: "small" });
  const b = bar();
  append(clear(el), [line, b.el]);
  for (;;) {
    let j;
    try { j = await api.at(node).get(`/imports/${enc(id)}`); } catch (e) { line.textContent = e.message; await sleep(2000); continue; }
    if (j.error) return j;
    const i = Math.max(0, STEPS.indexOf(j.step));
    line.textContent = t("import.step." + (j.step || "unpack"));
    b.set(((i + 1) / STEPS.length) * 100);
    if (j.done) return j;
    await sleep(1000);
  }
}

// resultDialog says how an import ended: the copy, its password once, and
// what it did not carry, with the way to its backups.
async function resultDialog(node, j) {
  if (j.error) {
    await open({ title: t("import.failed"), body: [notice("bad", j.error)], buttons: [{ label: t("common.close"), value: null }] });
    return;
  }
  const notes = j.notes || [];
  const go = await open({
    title: t("import.done", { name: j.name }),
    body: [
      h("p", null, t("import.doneBody", { of: (j.header && j.header.domain) || "" })),
      j.password ? h("p", null, t("staging.passwordOnce")) : null,
      j.password ? h("p", null, h("code", { class: "staging-password" }, j.password)) : null,
      j.deploying ? h("p", { class: "small" }, t("import.deploying")) : null,
      j.publishing ? h("p", { class: "small" }, t("import.publishing")) : null,
      (j.header && (j.header.backups || []).length) ? notice("info", t("import.restoreHint")) : null,
      notes.length ? h("p", { class: "small muted" }, t("staging.notes")) : null,
      notes.length ? h("ul", { class: "small" }, ...notes.map((n) => h("li", null, n))) : null,
    ],
    buttons: [{ label: t("common.close"), value: null }, { label: t("staging.openCopy"), value: "open", primary: true }],
  });
  if (go === "open") {
    if (node !== currentNode()) setCurrentNode(node);
    navigate(`/sites/${encodeURIComponent(j.name)}`);
  }
}

// importDialog uploads an export file to a node and makes a copy of it.
export async function importDialog() {
  const file = h("input", { type: "file", accept: ".gz,.tgz,application/gzip" });
  const nodes = importNodes();
  const where = h("select", null, ...nodes.map((x) => h("option", { value: x.id }, x.name)));
  if (nodes.length) where.value = currentNode();
  const name = h("input", { type: "text", autocomplete: "off", autocapitalize: "off", spellcheck: "false" });
  const publish = checkbox(t("sites.publish"), { checked: false });
  const stage = h("div", { class: "stack-sm" });
  const nameField = field(t("import.name"), name, t("import.nameHint"));
  const publishField = h("div", { class: "field" }, publish.el, h("div", { class: "hint" }, t("import.publishHint")));
  nameField.hidden = true;
  publishField.hidden = true;
  // A name without a dot is a project, and has nothing to publish.
  name.addEventListener("input", () => { if (header) publishField.hidden = !name.value.includes("."); });
  let id = "";
  let node = "";
  let header = null;

  // upload sends the file in pieces and reads what it holds.
  async function upload(showError) {
    const f = file.files && file.files[0];
    if (!f) { showError(t("import.pickFile")); return false; }
    node = nodes.length ? nodeKey(where.value) : currentNode();
    const b = bar();
    const line = h("p", { class: "small" }, t("import.uploading", { size: fmtBytes(f.size) }));
    append(clear(stage), [line, b.el]);
    const job = await api.at(node).post("/imports", { size: f.size });
    id = job.id;
    for (let off = 0; off < f.size;) {
      const piece = f.slice(off, off + PIECE);
      let r;
      for (let attempt = 0; ; attempt++) {
        try {
          r = await api.at(node).putRaw(`/imports/${enc(id)}?offset=${off}`, piece, "application/octet-stream");
          break;
        } catch (e) {
          // A piece cut by the network is sent again from where the
          // node says it has: a conflict names that offset.
          if (attempt >= 3) throw e;
          await sleep(1500 * (attempt + 1));
          const st = await api.at(node).get(`/imports/${enc(id)}`);
          if (st.received !== off) { off = st.received; r = { received: st.received }; break; }
        }
      }
      off = r.received;
      b.set((off / f.size) * 100);
    }
    line.textContent = t("import.reading");
    const seen = await api.at(node).post(`/imports/${enc(id)}/inspect`, {});
    header = seen.header;
    name.value = seen.name;
    clear(stage).append(headerView(header));
    if (seen.taken) showError(t("import.taken", { name: seen.name }));
    if (header.repository && !seen.github) stage.append(notice("warn", t("import.githubOff", { repo: header.repository })));
    file.disabled = true;
    where.disabled = true;
    nameField.hidden = false;
    publishField.hidden = !name.value.includes(".");
    return false;
  }

  const made = await open({
    title: t("import.title"),
    wide: true,
    body: [
      h("p", { class: "dim" }, t("import.body")),
      field(t("import.file"), file, t("import.fileHint")),
      nodes.length ? field(t("sites.node"), where, t("import.nodeHint")) : null,
      stage, nameField, publishField,
    ],
    buttons: [{ label: t("common.cancel"), value: null }, { label: t("import.go"), submit: true, primary: true }],
    onSubmit: async (_form, showError) => {
      showError("");
      if (!header) return upload(showError);
      const n = name.value.trim().toLowerCase();
      if (!n) { showError(t("import.name")); return false; }
      await api.at(node).post(`/imports/${enc(id)}/start`, { name: n, publish: publish.input.checked });
      return follow(node, id, stage);
    },
  });
  if (made) await resultDialog(node, made);
  else if (id && !header) api.at(node).del(`/imports/${enc(id)}`).catch(() => {});
}

// copyToNode streams a site's export to another node and imports it there.
export async function copyToNode(domain, otherNodes) {
  const sel = h("select", null, ...otherNodes.map((x) => h("option", { value: x.id }, x.name)));
  const name = h("input", { type: "text", placeholder: "test." + domain, autocomplete: "off", autocapitalize: "off", spellcheck: "false" });
  const isProject = !domain.includes(".");
  if (isProject) name.placeholder = domain + "-copy";
  const publish = checkbox(t("sites.publish"), { checked: false });
  const stage = h("div", { class: "stack-sm" });
  const made = await open({
    title: t("export.copyQ", { domain }),
    body: [
      h("p", { class: "dim" }, t("export.copyBody")),
      field(t("site.moveTo"), sel),
      field(t("import.name"), name, t("import.nameHint")),
      isProject ? null : h("div", { class: "field" }, publish.el, h("div", { class: "hint" }, t("import.publishHint"))),
      stage,
    ],
    buttons: [{ label: t("common.cancel"), value: null }, { label: t("export.copy"), submit: true, primary: true }],
    onSubmit: async (_form, showError) => {
      const path = `/sites/${enc(domain)}/export/send`;
      await api.post(path, { node: sel.value, name: name.value.trim().toLowerCase(), publish: publish.input.checked });
      const line = h("p", { class: "small" }, t("export.sending"));
      append(clear(stage), [line]);
      let s;
      for (;;) {
        await sleep(1000);
        try { s = await api.get(path); } catch (e) { line.textContent = e.message; continue; }
        line.textContent = s.step === "start" ? t("export.starting") : t("export.sent", { size: fmtBytes(s.bytes || 0) });
        if (s.done) break;
      }
      if (s.error) { showError(s.error); return false; }
      const node = nodeKey(sel.value);
      return { node, job: await follow(node, s.import, stage) };
    },
  });
  if (made) await resultDialog(made.node, made.job);
}

// standalone says the panel runs as an app from the home screen, where a
// link with download does nothing (an iPhone's) and the system browser
// is what downloads.
function standalone() {
  return window.navigator.standalone === true || (window.matchMedia && window.matchMedia("(display-mode: standalone)").matches);
}

// exportDialog has the site's node pack its export into a file, shows
// how it goes, and gives the link to download it: one that needs no
// session, so the phone's browser, or another machine, can open it.
async function exportDialog(domain) {
  const stage = h("div", { class: "stack-sm" });
  const path = `/sites/${enc(domain)}/export/prepare`;
  const node = currentNode();
  let stop = false;
  const run = (async () => {
    const line = h("p", { class: "small" }, t("export.packing"));
    append(clear(stage), [line]);
    try {
      let j = await api.post(path, {});
      while (!j.done && !stop) {
        await sleep(1000);
        j = await api.get(path);
        line.textContent = t("export.packed", { size: fmtBytes(j.bytes || 0) });
      }
      if (stop) return;
      if (j.error) { clear(stage).append(notice("bad", j.error)); return; }
      const href = "/api/v1" + (node ? `/nodes/${encodeURIComponent(node)}` : "") + j.path;
      const full = location.origin + href;
      const a = h("a", { class: "btn primary", href, download: j.file, target: standalone() ? "_blank" : null, rel: "noopener" }, t("export.get", { size: fmtBytes(j.bytes || 0) }));
      const copy = h("button", { type: "button", class: "btn" }, t("export.copyLink"));
      copy.addEventListener("click", async () => {
        try { await navigator.clipboard.writeText(full); copy.textContent = t("door.copied"); } catch { /* the link is on screen */ }
      });
      append(clear(stage), [
        h("p", null, t("export.ready", { file: j.file })),
        h("div", { class: "row-actions" }, a, copy),
        h("p", { class: "small muted" }, t("export.linkHint", { when: fmtTime(j.expires) })),
      ]);
    } catch (e) { clear(stage).append(notice("bad", e.message || String(e))); }
  })();
  await open({
    title: t("export.title", { domain }),
    body: [h("p", { class: "dim" }, t("export.downloadHint")), stage],
    buttons: [{ label: t("common.close"), value: null }],
  });
  stop = true;
  await run;
}

// exportEntry is the menu entry that exports the site.
export function exportEntry(domain) {
  return { label: t("export.download"), icon: "download", onClick: () => exportDialog(domain), title: t("export.downloadHint") };
}
