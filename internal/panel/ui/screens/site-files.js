// Files: a browser inside the site folder, a read-only viewer, an edit
// mode for text, and what a file manager does besides: upload, download,
// new folder, delete. The API refuses paths outside the folder; the panel
// still never builds a path from anything but what the API listed or a
// name typed here without "/" or "..", so a ".." never leaves here.

import { icon } from "../lib/icons.js";
import { h, clear, fmtBytes, fmtTime, fmtAgo } from "../lib/dom.js";
import { t } from "../lib/i18n.js";
import { api, apiURL, enc, qs } from "../lib/api.js";
import { loading, errorBox, empty } from "../components/page.js";
import { toast, toastError } from "../components/toast.js";
import { confirm, open, field } from "../components/dialog.js";

const TEXT_EXT = /\.(txt|md|json|js|mjs|cjs|ts|tsx|jsx|css|scss|html|htm|xml|yml|yaml|toml|ini|env|sh|bash|go|py|rb|rs|php|java|c|h|cpp|sql|csv|log|conf|cfg|lock|gitignore|dockerfile|service|svg)$/i;
const MAX_VIEW = 2 * 1024 * 1024;
// MAX_UPLOAD is sites.MaxUpload. PIECE stays under the 100 MB a Cloudflare
// tunnel lets through in one request, and under the WAF's default
// max_body (20m) too: the operator's own session on the panel's domain
// passes the WAF, a delegate with permission code does not, and 32 MB
// pieces (the chat's) were refused for them at the first one.
const MAX_UPLOAD = 8 * 1024 * 1024 * 1024;
const PIECE = 16 << 20;

const join = (dir, name) => (dir.endsWith("/") ? dir : dir + "/") + name;
const badName = (name) => !name || name === "." || name === ".." || /[/\\]/.test(name);

export function filesTab(domain) {
  const listBox = h("div", { class: "card pad0" });
  const viewBox = h("div", { class: "card file-view" });
  const el = h("div", { class: "files site-files" }, listBox, viewBox);
  let dir = "/";
  let current = null;

  let names = new Set();
  const status = h("div", { class: "files-status small muted", hidden: true, role: "status" });
  const picker = h("input", { type: "file", multiple: true, hidden: true });
  picker.addEventListener("change", () => { upload([...picker.files]); picker.value = ""; });

  async function browse(path) {
    dir = path;
    clear(listBox).append(loading());
    try {
      const items = await api.get(`/sites/${enc(domain)}/files` + qs({ path }));
      names = new Set((items || []).map((it) => it.name));
      clear(listBox);
      const head = h("div", { class: "log-bar", "aria-label": t("files.path") }, h("span", { class: "path grow" }, path));
      const tools = h("div", { class: "files-tools" },
        h("button", { type: "button", class: "btn sm", onClick: () => picker.click() }, icon("upload"), t("files.upload")),
        h("button", { type: "button", class: "btn sm", onClick: mkdir }, icon("folder"), t("files.newFolder")),
        h("a", { class: "icon-btn sm", href: apiURL(`/sites/${enc(domain)}/download.zip` + qs(path === "/" ? {} : { path })), download: "", title: t("files.downloadFolder"), "aria-label": t("files.downloadFolder") }, icon("download", { size: 16 })),
      );
      listBox.append(h("div", { class: "card-head files-head" }, head, tools), status, picker);
      const ul = h("ul", { class: "file-list" });
      if (path !== "/") {
        const up = path.replace(/\/[^/]+\/?$/, "") || "/";
        ul.append(h("li", null, h("button", { type: "button", onClick: () => browse(up) }, icon("chevronRight", { class: "up", size: 16 }), "..")));
      }
      const sorted = [...(items || [])].sort((a, b) => (b.dir - a.dir) || a.name.localeCompare(b.name));
      for (const it of sorted) {
        const full = join(path, it.name);
        ul.append(h("li", null,
          h("button", { type: "button", class: "file-open", onClick: () => it.dir ? browse(full) : view(full, it) },
            icon(it.dir ? "folder" : "file", { size: 16 }),
            h("span", { class: "truncate" }, it.name),
            it.dir ? null : h("span", { class: "size" }, fmtBytes(it.size)),
          ),
          it.dir ? null : h("a", { class: "file-act", href: fileURL(full), download: it.name, title: t("files.download"), "aria-label": t("files.downloadNamed", { name: it.name }) }, icon("download", { size: 15 })),
          // The manifest is changed from its editor; the API refuses it.
          full === "/site.json" ? null : h("button", { type: "button", class: "file-act danger", title: t("files.delete"), "aria-label": t("files.deleteNamed", { name: it.name }), onClick: () => remove(full, it) }, icon("trash", { size: 15 })),
        ));
      }
      if (sorted.length === 0) ul.append(h("li", { class: "site-none files-empty" }, t("files.emptyDir")));
      listBox.append(ul);
    } catch (e) {
      clear(listBox).append(errorBox(e));
    }
  }

  const fileURL = (path) => apiURL(`/sites/${enc(domain)}/file` + qs({ path, download: 1 }));

  async function mkdir() {
    const input = h("input", { type: "text", name: "name", autocomplete: "off", spellcheck: "false" });
    const made = await open({
      title: t("files.newFolderIn", { path: dir }),
      body: field(t("files.folderName"), input),
      buttons: [{ label: t("common.cancel"), value: null }, { label: t("files.create"), submit: true, primary: true }],
      onSubmit: async (_form, showError) => {
        const name = input.value.trim();
        if (badName(name)) { showError(t("files.badName")); return false; }
        await api.post(`/sites/${enc(domain)}/dirs` + qs({ path: join(dir, name) }));
        return name;
      },
    });
    if (made) { toast(t("files.folderMade", { name: made }), "ok"); browse(dir); }
  }

  async function remove(path, it) {
    const ok = await confirm({
      title: t("files.deleteQ", { name: it.name }),
      body: it.dir ? t("files.deleteFolderBody") : t("files.deleteFileBody"),
      confirmLabel: t("files.delete"),
      danger: true,
    });
    if (!ok) return;
    try {
      await api.del(`/sites/${enc(domain)}/file` + qs({ path }));
      toast(t("files.deleted", { name: it.name }), "ok");
      if (current && (current === path || current.startsWith(path + "/"))) {
        current = null;
        clear(viewBox).append(empty(t("files.pick"), t("files.pickHint"), null, "file"));
      }
      browse(dir);
    } catch (e) { toastError(e); }
  }

  // upload sends each file in pieces of PIECE, each with the offset it
  // starts at, and done on the last: the file takes its name only then,
  // so a site never reads half of one.
  let uploading = false;
  async function upload(files) {
    if (!files.length) return;
    if (uploading) { toast(t("files.uploadBusy"), "bad"); return; }
    const into = dir;
    const taken = files.filter((f) => names.has(f.name)).map((f) => f.name);
    if (taken.length && !(await confirm({
      title: t("files.replaceQ"),
      body: t("files.replaceBody", { names: taken.join(", ") }),
      confirmLabel: t("files.replace"),
      danger: true,
    }))) return;
    uploading = true;
    let sent = 0;
    try {
      for (const f of files) {
        if (f.size > MAX_UPLOAD) { toast(t("files.uploadTooBig", { name: f.name }), "bad"); continue; }
        const type = f.type || "application/octet-stream";
        try {
          for (let off = 0; off === 0 || off < f.size; off += PIECE) {
            const pct = f.size ? Math.floor((off / f.size) * 100) : 0;
            status.hidden = false;
            status.textContent = t("files.uploading", { name: f.name, pct });
            const last = off + PIECE >= f.size;
            await api.postRaw(`/sites/${enc(domain)}/upload` + qs({ path: join(into, f.name), offset: off, done: last ? 1 : undefined }), f.slice(off, off + PIECE), type);
          }
          sent++;
        } catch (e) { toastError(e); }
      }
    } finally {
      uploading = false;
      status.hidden = true;
    }
    if (sent) toast(t("files.uploaded", { count: sent }), "ok");
    if (dir === into) browse(dir);
  }

  // A drop on the list goes into the folder it shows.
  const carriesFiles = (e) => e.dataTransfer && [...e.dataTransfer.types].includes("Files");
  let depth = 0;
  listBox.addEventListener("dragenter", (e) => { if (!carriesFiles(e)) return; depth++; listBox.classList.add("dropping"); });
  listBox.addEventListener("dragleave", () => { if (depth && --depth === 0) listBox.classList.remove("dropping"); });
  listBox.addEventListener("dragover", (e) => { if (carriesFiles(e)) e.preventDefault(); });
  listBox.addEventListener("drop", (e) => {
    if (!carriesFiles(e)) return;
    e.preventDefault();
    depth = 0;
    listBox.classList.remove("dropping");
    upload([...e.dataTransfer.files]);
  });

  async function view(path, meta) {
    current = path;
    clear(viewBox).append(loading());
    const isText = TEXT_EXT.test(path) || !/\.[a-z0-9]+$/i.test(path);
    if ((meta && meta.size > MAX_VIEW)) {
      clear(viewBox).append(
        h("div", { class: "log-bar" }, h("span", { class: "path grow" }, path), h("a", { class: "btn sm", href: fileURL(path), download: path.split("/").pop() }, icon("download"), t("files.download"))),
        empty(t("files.tooBig"), t("files.tooBigHint", { size: fmtBytes(meta.size) }), null, "file"),
      );
      return;
    }
    try {
      const text = await api.text(`/sites/${enc(domain)}/file` + qs({ path }));
      const binary = !isText && /[\x00-\x08\x0E-\x1F]/.test(text.slice(0, 4000));
      clear(viewBox);
      const editBtn = h("button", { type: "button", class: "btn sm", hidden: binary }, icon("edit"), t("files.edit"));
      const dl = h("a", { class: "btn sm", href: fileURL(path), download: path.split("/").pop() }, icon("download"), t("files.download"));
      const bar = h("div", { class: "log-bar" }, h("span", { class: "path grow" }, path), meta ? h("span", { class: "small muted", title: fmtTime(meta.mtime) }, fmtBytes(meta.size), " · ", fmtAgo(meta.mtime, t)) : null, dl, editBtn);
      const pre = h("pre", { class: "log", tabindex: "0" }, binary ? t("files.binary") : (text || t("files.emptyFile")));
      viewBox.append(bar, pre);
      editBtn.addEventListener("click", () => edit(path, text, meta));
    } catch (e) {
      clear(viewBox).append(errorBox(e));
    }
  }

  function edit(path, text, meta) {
    clear(viewBox);
    const ta = h("textarea", { class: "mono", spellcheck: "false", "aria-label": path });
    ta.value = text;
    const save = h("button", { type: "button", class: "btn primary sm" }, t("common.save"));
    const cancel = h("button", { type: "button", class: "btn sm" }, t("common.cancel"));
    const bar = h("div", { class: "log-bar" }, h("span", { class: "path grow" }, path), cancel, save);
    viewBox.append(bar, ta);
    ta.addEventListener("keydown", (e) => { if ((e.ctrlKey || e.metaKey) && e.key === "s") { e.preventDefault(); save.click(); } });
    cancel.addEventListener("click", async () => {
      if (ta.value !== text && !(await confirm({ title: t("files.discardQ"), body: t("files.discardBody"), confirmLabel: t("files.discard"), danger: true }))) return;
      view(path, meta);
    });
    save.addEventListener("click", async () => {
      save.classList.add("busy");
      try {
        await api.putRaw(`/sites/${enc(domain)}/file` + qs({ path }), ta.value, "text/plain; charset=utf-8");
        toast(t("files.saved", { path }), "ok");
        view(path, meta ? { ...meta, size: new Blob([ta.value]).size, mtime: new Date().toISOString() } : null);
        browse(dir);
      } catch (e) { toastError(e); } finally { save.classList.remove("busy"); }
    });
    ta.focus();
  }

  clear(viewBox).append(empty(t("files.pick"), t("files.pickHint"), null, "file"));
  browse("/");
  return { el, destroy() { current = null; } };
}
