// Where a country comes from, said beside every country rule: Cloudflare
// when its proxy is in front, the house's own table otherwise. Before the
// table, the panel said "the edge gives it" and a rule on a name with the
// proxy off looked set while it matched no one; now the line says which
// table, from which month, or that there is none yet.

import { h } from "../lib/dom.js";
import { icon } from "../lib/icons.js";
import { t } from "../lib/i18n.js";

const fmtMonth = (m) => {
  const [y, mo] = String(m || "").split("-").map(Number);
  if (!y || !mo) return m || "";
  return new Date(Date.UTC(y, mo - 1, 15)).toLocaleDateString(undefined, { month: "long", year: "numeric", timeZone: "UTC" });
};

export function geoLine(geo) {
  geo = geo || {};
  const credit = h("a", { href: geo.credit_url || "https://db-ip.com", target: "_blank", rel: "noopener" }, geo.credit || "IP Geolocation by DB-IP");
  const ready = geo.ranges > 0;
  const text = ready
    ? t("geo.ready", { month: fmtMonth(geo.month), n: Number(geo.ranges).toLocaleString() })
    : t("geo.missing");
  return h("div", { class: "geo-line" + (ready ? "" : " warn") },
    icon(ready ? "globe" : "alert", { size: 16 }),
    h("div", null,
      h("p", null, t("geo.how")),
      h("p", { class: "muted" }, text, " ", credit, "."),
      !ready && geo.error ? h("p", { class: "muted small mono" }, geo.error) : null));
}
