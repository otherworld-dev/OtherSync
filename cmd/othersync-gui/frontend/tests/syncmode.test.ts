import { test } from "node:test";
import assert from "node:assert/strict";
import {
  accountName, adoptResult, anyLive, convertingAccount, finishedSwitches, fmtBytes,
  freshFromAdopt, freshFromRevert, modeCommand, revertResult,
} from "../src/syncmode.ts";
import type { AccountEntry } from "../src/accounts.ts";

function acct(id: string, over: Partial<AccountEntry> = {}): AccountEntry {
  return {
    id, user: id, server: "https://example.com/cloud", active: false, status: "",
    route: "", routeReason: "", running: true, syncing: false, localAddress: "",
    localPinned: false, sidebarName: "", sidebarAuto: "", sidebarLabel: id, sidebarShown: true,
    syncMode: "live", switching: "", switchDone: 0, switchTotal: 0, stillVirtual: "", ...over,
  };
}

test("modeCommand names the account, whatever its id holds", () => {
  assert.equal(modeCommand("Test User@example.com", "live-scan"), "acct:Test User@example.com\nlive-scan");
});

test("a scan that finds files asks", () => {
  const sum = { keep: 0, conflict: 0, upload: 2, replace: 0, uploadBytes: 10, dir: "C:\\x" };
  assert.deepEqual(adoptResult(JSON.stringify(sum)), { kind: "ask", summary: sum });
  const rev = { hydrated: 0, dehydrated: 0, ignored: 0, unsynced: 1, downloadBytes: 0, folders: 0, dir: "C:\\x" };
  assert.deepEqual(revertResult(JSON.stringify(rev)), { kind: "ask", summary: rev });
});

test("an empty folder, or nothing mounted, switches straight away", () => {
  assert.deepEqual(adoptResult(JSON.stringify({ keep: 0, conflict: 0, upload: 0, replace: 0, dir: "C:\\x" })), { kind: "switch" });
  assert.deepEqual(revertResult(JSON.stringify({ hydrated: 0, dehydrated: 0, error: "" })), { kind: "switch" });
});

test("folders nobody has opened are asked about on their own", () => {
  assert.equal(revertResult(JSON.stringify({ hydrated: 0, dehydrated: 0, ignored: 0, unsynced: 0, unopened: 2, unopenedBytes: -1, dir: "d" })).kind, "ask");
});

test("an error, or an answer that isn't a summary, never switches", () => {
  assert.deepEqual(adoptResult('{"error":"offline"}'), { kind: "error", message: "offline" });
  assert.deepEqual(revertResult("Managed"), { kind: "error", message: "Managed" });
  assert.equal(adoptResult("").kind, "error");
  assert.equal(adoptResult("null").kind, "error");
});

test("start fresh counts everything and warns about what is only here", () => {
  assert.deepEqual(
    freshFromAdopt({ keep: 5, conflict: 1, upload: 2, replace: 3, uploadBytes: 0, dir: "d" }),
    { target: "ondemand", dir: "d", total: 11, localOnly: 2, changed: 1 });
  assert.deepEqual(
    freshFromRevert({ hydrated: 1, dehydrated: 2, ignored: 3, unsynced: 4, downloadBytes: 0, unopened: 5, unopenedBytes: 0, folders: 1, dir: "d" }),
    { target: "live", dir: "d", total: 10, localOnly: 0, changed: 0 });
});

test("convertingAccount finds a conversion either way, not a scan", () => {
  assert.equal(convertingAccount([acct("a", { switching: "scan" }), acct("b", { switching: "revert" })])?.id, "b");
  assert.equal(convertingAccount([acct("a", { switching: "convert" })])?.id, "a");
  assert.equal(convertingAccount([acct("a", { switching: "switch" })]), undefined);
});

test("finishedSwitches lists accounts whose change has ended", () => {
  const before = [acct("a", { switching: "revert" }), acct("b", { switching: "scan" }), acct("c")];
  const after = [acct("a"), acct("b", { switching: "scan" }), acct("c")];
  assert.deepEqual(finishedSwitches(before, after), ["a"]);
  assert.deepEqual(finishedSwitches([], after), []);
});

test("anyLive goes by every account", () => {
  assert.equal(anyLive([acct("a", { syncMode: "ondemand" }), acct("b")]), true);
  assert.equal(anyLive([acct("a", { syncMode: "ondemand" })]), false);
});

test("accountName is only given when there is a choice", () => {
  assert.equal(accountName([acct("amy")], "amy"), "");
  assert.equal(accountName([acct("amy"), acct("bob")], "bob"), "bob on example.com");
});

test("fmtBytes", () => {
  assert.equal(fmtBytes(0), "0 MB");
  assert.equal(fmtBytes(10), "1 KB");
  assert.equal(fmtBytes(5 * 1024 * 1024), "5 MB");
  assert.equal(fmtBytes(1.5 * 1024 ** 3), "1.5 GB");
});
