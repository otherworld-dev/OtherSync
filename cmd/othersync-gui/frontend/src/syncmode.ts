// File availability logic for the Settings window: the commands sent for one
// account, what a scan's answer means, and which change is under way. Pure, so
// it is tested in node. The Go side is syncmode.go and switchjobs.go.
import type { AccountEntry } from "./accounts";

export type Mode = "live" | "ondemand";

// The command string for one account (App.SetSyncMode's argument).
export function modeCommand(acctId: string, cmd: string): string {
  return `acct:${acctId}\n${cmd}`;
}

// What "ondemand-scan" found in the folder.
export type AdoptSummary = {
  keep: number; conflict: number; upload: number; replace: number;
  uploadBytes: number; dir: string; error?: string;
};

// What "live-scan" found in the virtual folder.
export type RevertSummary = {
  hydrated: number; dehydrated: number; ignored: number; unsynced: number;
  downloadBytes: number; folders: number; dir: string; error?: string;
  unopened: number; unopenedBytes: number; // folders never opened here; -1 = size not known
};

export type ScanResult<T> =
  | { kind: "error"; message: string } // nothing changed; say why
  | { kind: "ask"; summary: T }        // files there: the user decides
  | { kind: "switch" };                // nothing to ask about: switch now

function read(raw: string): any {
  try { return JSON.parse(raw); } catch { return null; }
}

// An answer that isn't a summary is never taken as "nothing there": switching
// on it would skip the question about the user's files.
function result<T>(raw: string, counts: (s: any) => number[]): ScanResult<T> {
  const s = read(raw);
  if (!s || typeof s !== "object") return { kind: "error", message: raw || "Couldn't check the folder. Nothing has been changed." };
  if (s.error) return { kind: "error", message: s.error };
  return counts(s).some((n) => n > 0) ? { kind: "ask", summary: s as T } : { kind: "switch" };
}

export const adoptResult = (raw: string) =>
  result<AdoptSummary>(raw, (s) => [s.keep, s.conflict, s.upload, s.replace]);
export const revertResult = (raw: string) =>
  result<RevertSummary>(raw, (s) => [s.hydrated, s.dehydrated, s.ignored, s.unsynced, s.unopened]);

// "Start fresh": switch without keeping the local files.
export type Fresh = { target: Mode; dir: string; total: number; localOnly: number; changed: number };

export function freshFromAdopt(s: AdoptSummary): Fresh {
  return {
    target: "ondemand", dir: s.dir,
    total: (s.keep || 0) + (s.replace || 0) + (s.upload || 0) + (s.conflict || 0),
    localOnly: s.upload || 0, changed: s.conflict || 0,
  };
}
export function freshFromRevert(s: RevertSummary): Fresh {
  return {
    target: "live", dir: s.dir,
    total: (s.hydrated || 0) + (s.dehydrated || 0) + (s.ignored || 0) + (s.unsynced || 0),
    localOnly: 0, changed: 0,
  };
}

// The account whose files are being converted (either way), which the window
// shows progress for. If two are (picked up again after a restart), they take
// turns.
export function convertingAccount(accounts: AccountEntry[]): AccountEntry | undefined {
  return accounts.find((a) => a.switching === "convert" || a.switching === "revert");
}

// Accounts whose change has ended between two readings of the list. Ending one
// changes the account's folder list as well as its mode.
export function finishedSwitches(before: AccountEntry[], after: AccountEntry[]): string[] {
  return after
    .filter((a) => !a.switching && before.some((b) => b.id === a.id && b.switching))
    .map((a) => a.id);
}

// The badge hint is about files that sync live: shown when any account's do.
export function anyLive(accounts: AccountEntry[]): boolean {
  return accounts.some((a) => a.syncMode === "live");
}

// How the dialogs name an account: only when there is more than one.
export function accountName(accounts: AccountEntry[], id: string): string {
  const a = accounts.find((x) => x.id === id);
  if (!a || accounts.length < 2) return "";
  let host = a.server;
  try { host = new URL(a.server).host; } catch { /* shown as it is */ }
  return `${a.user} on ${host}`;
}

export function fmtBytes(bytes: number): string {
  if (!bytes) return "0 MB";
  if (bytes < 1024 * 1024) return Math.max(1, Math.round(bytes / 1024)) + " KB";
  if (bytes < 1024 * 1024 * 1024) return Math.round(bytes / (1024 * 1024)) + " MB";
  return (bytes / (1024 * 1024 * 1024)).toFixed(1) + " GB";
}
