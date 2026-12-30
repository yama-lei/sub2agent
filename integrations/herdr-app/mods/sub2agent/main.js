// The sub2agent page: sign in, the account behind the key, the quota of the
// server's accounts and what was used. `sub account` reads config.toml and
// asks the server, so the API key never reaches this code; `sub acp --login`
// asks for the key in a terminal of its own.

import { View, div, svg, image } from "gpui-kit";
import { v_flex, h_flex } from "gpui-base";
import { checking, exec, run, theme, watchFolder, window as app } from "herdr";
import { agent, count, money, parse, part, readAt, resets, tokens, total } from "./format.js";

const RANGES = [7, 30, 90];
const EVERY = 60_000;
const READ_TIMEOUT = 60_000;
// The server asks each account's own CLI.
const QUOTA_TIMEOUT = 5 * 60_000;
const CHART_H = 96;

export default class Sub2agent extends View {
  init(_props, cx) {
    this.days = RANGES[0];
    this.asked = 0;
    if (checking()) return;
    this.load(cx);
    cx.timer.every(EVERY, (cx) => { if (app()?.visible && !this.busy) this.load(cx); });
  }

  /** Reads everything again. A later call wins over one still running. */
  load(cx, quota = false) {
    const asked = ++this.asked;
    this.busy = quota ? "quota" : "read";
    cx.notify();
    cx.spawn(async (cx) => {
      let data = null, problem = "", old = false;
      try {
        // An older sub would take "account" for the name of an agent.
        if (!this.known) old = (await exec("sub", ["help", "account"])).code !== 0;
        if (!old) {
          this.known = true;
          const args = ["account", "--days", String(this.days)];
          if (quota) args.push("--refresh-quota");
          data = parse(await exec("sub", args, { timeout: quota ? QUOTA_TIMEOUT : READ_TIMEOUT }));
        }
      } catch (e) { problem = String(e?.message ?? e); }
      if (asked !== this.asked) return;
      this.busy = null;
      this.old = old;
      this.problem = problem;
      // Figures stay through a failed read; watch() drops another account's.
      if (data) this.data = data;
      if (data) this.watch(cx, data.config);
      cx.notify();
    });
  }

  /** A sign-in, here or in any terminal, shows at once. */
  watch(cx, config) {
    if (this.watching || !config) return;
    this.watching = true;
    cx.spawn(async (cx) => {
      try {
        const folder = config.replace(/[/\\][^/\\]*$/, "");
        for (;;) {
          const paths = await watchFolder(folder);
          if (!paths.some((p) => p === config || p === folder)) continue;
          this.data = null;
          this.load(cx);
        }
      } catch { this.watching = false; } // No such folder yet: the timer reads.
    });
  }

  login() {
    run("tab.new", { name: "sub2agent sign-in", argv: ["sub", "acp", "--login"] });
  }

  render(_cx) {
    const t = theme();
    const d = this.data;
    const page = v_flex().w_full().max_w(920).mx_auto().p(24).gap(20).child(this.header(t));
    if (this.old) page.child(note(t, "This page needs a newer sub.", "Update it with sub update, then choose Refresh."));
    else if (this.problem) page.child(note(t, "Could not read the account.", this.problem));
    if (!d) {
      if (!this.old && !this.problem) page.child(div().text_color(t.muted).child("Reading the account…"));
    } else if (!d.signed_in) page.child(this.signIn(t, d));
    else {
      page.child(this.account(t, d)).child(this.quota(t, d)).child(this.usage(t, d));
    }
    return div().id("sub2agent").size_full().bg(t.background).text_color(t.foreground).text_size(13)
      .overflow_y_scrollbar().child(page);
  }

  header(t) {
    const d = this.data;
    return h_flex().w_full().gap(8).items_center()
      .child(v_flex().flex_1().min_w(0).gap(2)
        .child(div().text_size(20).font_semibold().child("sub2agent"))
        .child(div().text_size(12).text_color(t.muted).truncate().child(d?.server || "No server set")))
      .when(Boolean(d?.signed_in), (el) => el.child(button(t, "switch", "Switch account", () => this.login())))
      .child(button(t, "refresh", this.busy === "read" ? "Reading…" : "Refresh", this.busy ? null : (cx) => this.load(cx)));
  }

  signIn(t, d) {
    const why = d.errors.me;
    return card(t).items_start().gap(12)
      .child(div().text_size(15).font_semibold().child("Sign in to your server"))
      .child(div().text_color(t.muted).child("A terminal asks for the server address and your API key. The key is checked, then saved in sub's own config."))
      .when(Boolean(why), (el) => el.child(div().text_color(t.blocked).child(why)))
      .child(button(t, "sign-in", "Sign in", () => this.login(), true));
  }

  account(t, d) {
    const me = d.me;
    if (!me) return section(t, "Account").child(note(t, "The account could not be read.", d.errors.me));
    const limit = me.daily_budget_usd;
    const agents = me.agents.filter((a) => a.allowed);
    return section(t, "Account").child(card(t).gap(14)
      .child(h_flex().w_full().gap(8).items_center()
        .child(div().text_size(15).font_semibold().child(me.user))
        .when(me.admin, (el) => el.child(div().px(6).rounded(5).bg(t.raised).text_size(11).text_color(t.muted).child("Admin")))
        .child(div().flex_1().min_w(0).truncate().text_color(t.muted).child(me.email ?? "")))
      .child(v_flex().w_full().gap(6)
        .child(h_flex().w_full().justify_between()
          .child(div().text_color(t.muted).child("Spent today (UTC)"))
          .child(div().child(limit > 0 ? `${money(me.spent_today_usd)} of ${money(limit)}` : `${money(me.spent_today_usd)} · no daily limit`)))
        .when(limit > 0, (el) => el.child(meter(t, part(me.spent_today_usd, limit)))))
      .child(h_flex().w_full().flex_wrap().gap(8).children(agents.map((a) =>
        h_flex().gap(6).px(8).py(5).items_center().rounded(7).border_1().border_color(t.border)
          .child(logo(t, a.name)).child(agent(a.name).name)
          .child(div().text_size(12).text_color(a.ready ? t.done : t.dim).child(a.ready ? "✓ ready" : "○ no account ready"))))));
  }

  quota(t, d) {
    const now = Date.now() / 1000;
    const reading = this.busy === "quota";
    const el = section(t, "Account quota", d.me?.admin
      ? button(t, "read-quota", reading ? "Asking the accounts…" : "Read now", this.busy ? null : (cx) => this.load(cx, true)) : null);
    if (!d.quota) return el.child(note(t, "The quota could not be read.", d.errors.quota));
    if (!d.quota.accounts.length) return el.child(div().text_color(t.muted).child("The server has no quota readings for your agents."));
    return el.children(d.quota.accounts.map((a) => card(t).gap(12)
      .child(h_flex().w_full().gap(8).items_center().child(logo(t, a.agent))
        .child(div().font_semibold().child(agent(a.agent).name))
        .child(div().flex_1().min_w(0).truncate().text_color(t.muted).child(a.account))
        .child(div().text_size(12).text_color(t.dim).child(readAt(a.read_at, now))))
      .when(Boolean(a.error), (c) => c.child(div().text_size(12).text_color(t.blocked).child(`Last try failed: ${a.error}`)))
      .children((a.windows ?? []).map((w) => v_flex().w_full().gap(5)
        .child(h_flex().w_full().gap(8)
          .child(div().flex_1().min_w(0).truncate().child([w.group, w.name].filter(Boolean).join(" · ")))
          .child(div().text_size(12).text_color(t.dim).child(resets(w.resets_at, now)))
          .child(div().child(`${Math.round(w.used_percent)}% used`)))
        .child(meter(t, part(w.used_percent, 100)))))));
  }

  usage(t, d) {
    const ranges = h_flex().gap(4).children(RANGES.map((n) => button(t, `days-${n}`, `${n} days`, (cx) => {
      this.days = n;
      this.hovered = null;
      this.load(cx);
    }, n === this.days)));
    const el = section(t, "Usage", ranges);
    if (!d.usage) return el.child(note(t, "The usage could not be read.", d.errors.usage));
    const { days, models } = d.usage;
    const sum = total(days);
    const most = Math.max(...days.map((x) => x.cost_usd), 0);
    const day = days.find((x) => x.date === this.hovered);
    const shown = day ? { turns: day.turns, tokens: tokens(day), cost: day.cost_usd } : sum;
    const gap = days.length > 31 ? 1 : 3;
    return el.child(card(t).gap(12)
      .child(h_flex().w_full().gap(12).items_end()
        .child(div().text_size(22).font_semibold().child(money(shown.cost)))
        .child(div().flex_1().text_color(t.muted).child(`${count(shown.turns)} turns · ${count(shown.tokens)} tokens`))
        .child(div().text_size(12).text_color(t.dim).child(day ? day.date : `last ${days.length} days, cost per day`)))
      .child(h_flex().w_full().h(CHART_H).gap(gap).items_end().border_b(1).border_color(t.border)
        .children(days.map((x) => v_flex().id(`day-${x.date}`).flex_1().h_full().justify_end()
          .on_hover((on, cx) => {
            if (on) this.hovered = x.date;
            else if (this.hovered === x.date) this.hovered = null;
            cx.notify();
          })
          .child(div().w_full().max_w(24).mx_auto().rounded_t(days.length > 31 ? 1 : 4)
            .h(x.cost_usd > 0 ? Math.max(2, part(x.cost_usd, most) * (CHART_H - 4)) : 0)
            .bg(t.accent).opacity(!day || day === x ? 1 : 0.45)))))
      .child(h_flex().w_full().justify_between().text_size(11).text_color(t.dim)
        .child(days[0]?.date ?? "").child(days.at(-1)?.date ?? ""))
      .when(models.length > 0, (c) => c.child(table(t, models))));
  }
}

function table(t, models) {
  const line = (model, turns, used, cost, color) => h_flex().w_full().gap(10).py(5).text_color(color)
    .child(model.flex_1().min_w(0))
    .child(h_flex().w(64).flex_none().justify_end().child(turns))
    .child(h_flex().w(80).flex_none().justify_end().child(used))
    .child(h_flex().w(80).flex_none().justify_end().child(cost));
  return v_flex().w_full().text_size(12.5)
    .child(line(div().child("Model"), "Turns", "Tokens", "Cost", t.dim))
    .children(models.map((m) => line(
      h_flex().gap(6).items_center().child(logo(t, m.agent)).child(div().min_w(0).truncate().child(m.model || agent(m.agent).name)),
      count(m.turns), count(tokens(m)), money(m.cost_usd), t.foreground).border_t(1).border_color(t.border)));
}

function logo(t, id) {
  const a = agent(id);
  return a.tint ? svg(a.icon).size(15).flex_none().text_color(t.foreground) : image(a.icon).size(15).flex_none();
}

function section(t, title, control) {
  return v_flex().w_full().gap(8)
    .child(h_flex().w_full().h(28).items_center().justify_between()
      .child(div().font_semibold().child(title))
      .when(Boolean(control), (el) => el.child(control)));
}

const card = (t) => v_flex().w_full().p(16).rounded(10).border_1().border_color(t.border).bg(t.surface);

const note = (t, what, why) => card(t).gap(4).child(div().font_semibold().child(what))
  .child(div().text_color(t.muted).child(why || "The server gave no reason."));

// The number stands beside it, so the color is not the only sign.
const meter = (t, share) => h_flex().w_full().h(6).rounded(3).bg(t.raised)
  .child(div().h(6).rounded(3).w(`${share * 100}%`).bg(share >= 0.9 ? t.blocked : t.accent));

function button(t, id, label, action, primary = false) {
  return h_flex().id(id).h(28).px(10).flex_none().items_center().rounded(7).border_1().border_color(t.border)
    .text_size(12.5).bg(primary ? t.solid : t.raised).text_color(primary ? t.solid_foreground : t.foreground)
    .when(Boolean(action), (el) => el.cursor_pointer().hover((s) => s.opacity(0.85)).on_click((_e, cx) => action(cx)))
    .when(!action, (el) => el.opacity(0.5))
    .child(label);
}
