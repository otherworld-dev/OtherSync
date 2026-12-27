// Account list logic for the Settings window: which entry is selected and
// which entries need the user's attention. Pure, so it is tested in node.

export type AccountEntry = {
  id: string;
  user: string;
  server: string;
  active: boolean;
  status: string;
  route: string;
  routeReason: string;
  running: boolean;
  syncing: boolean;
  localAddress: string;
  localPinned: boolean;
  sidebarName: string;
  sidebarAuto: string;
  sidebarLabel: string;
  sidebarShown: boolean;
  // File availability, "live" or "ondemand" ("" = couldn't be read), and the
  // change being made to it, if any, with its progress (see syncmode.ts).
  syncMode: string;
  switching: string; // "" | "scan" | "convert" | "revert" | "switch" | "finish"
  switchDone: number;
  switchTotal: number;
  // Why a live account's folder isn't syncing yet: it still holds virtual
  // files ("" = it doesn't). "finish" is turning them back.
  stillVirtual: string;
  // Why a virtual-files account has no folder connected ("" = it has).
  notMounted: string;
};

export type AppPage = "sync" | "exclusions" | "appearance" | "general";

export type Selection =
  | { kind: "account"; id: string }
  | { kind: "app"; page: AppPage }
  | { kind: "signedout" };

const appPages: readonly string[] = ["sync", "exclusions", "appearance", "general"];

export function needsAttention(a: AccountEntry): boolean {
  return !a.running || a.status === "Sign in again";
}

// Held back until its last virtual files are turned back, and nothing is doing
// that: the user has to.
export function stuckVirtual(a: AccountEntry): boolean {
  return !!a.stillVirtual && a.switching !== "finish";
}

// The active account, else the first, else the signed-out view.
function fallback(accounts: AccountEntry[]): Selection {
  const pick = accounts.find((a) => a.active) ?? accounts[0];
  return pick ? { kind: "account", id: pick.id } : { kind: "signedout" };
}

export function initialSelection(accounts: AccountEntry[], tab: string): Selection {
  if (appPages.includes(tab)) return { kind: "app", page: tab as AppPage };
  // "account:<id>": one account's page, e.g. for a folder paused for review.
  if (tab.startsWith("account:")) {
    const id = tab.slice("account:".length);
    if (accounts.some((a) => a.id === id)) return { kind: "account", id };
  }
  return fallback(accounts);
}

export function nextSelection(accounts: AccountEntry[], cur: Selection): Selection {
  if (cur.kind === "app") return cur;
  if (cur.kind === "account" && accounts.some((a) => a.id === cur.id)) return cur;
  return fallback(accounts);
}

export function sidebarClashes(accounts: AccountEntry[]): Set<string> {
  const byLabel = new Map<string, string[]>();
  for (const a of accounts) {
    if (a.sidebarShown === false) continue; // a hidden entry can't be confused with another
    byLabel.set(a.sidebarLabel, [...(byLabel.get(a.sidebarLabel) ?? []), a.id]);
  }
  const out = new Set<string>();
  for (const ids of byLabel.values()) if (ids.length > 1) ids.forEach((i) => out.add(i));
  return out;
}
