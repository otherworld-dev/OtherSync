<script lang="ts">
  // Changing one account's file availability: the scan, the questions and the
  // progress. Mounted once by Settings, outside its pages, so its dialogs cover
  // the whole window whatever page is selected: a scan or conversion stays in
  // view (with its Cancel) when a deep link moves to another page, and the
  // account pages can't change folders or offline pins mid-switch. Everything
  // here is about the account it was started for, and names it when there is
  // more than one.
  import { tick } from "svelte";
  import { App } from "../bindings/github.com/otherworld-dev/othersync/cmd/othersync-gui";
  import { tell } from "./dialogs.svelte";
  import type { AccountEntry } from "./accounts";
  import {
    accountName, adoptResult, convertingAccount, fmtBytes, freshFromAdopt, freshFromRevert, modeCommand, revertResult,
    type AdoptSummary, type Fresh, type Mode, type RevertSummary,
  } from "./syncmode";

  let { accounts, brandName, refresh, pending = $bindable() }: {
    accounts: AccountEntry[];
    brandName: string;
    // Re-reads the account list (and with it every account's mode and progress).
    refresh: () => Promise<void>;
    // The choice being acted on, so the account's control can show it until it
    // is either made or turned down. null = none.
    pending: { acct: string; mode: Mode } | null;
  } = $props();

  let acctId = $state("");              // the account the dialogs below are for
  let scanning = $state(false);
  let adopt = $state<AdoptSummary | null>(null);
  let revert = $state<RevertSummary | null>(null);
  let fresh = $state<Fresh | null>(null);
  let working = $state<"" | "switch" | "fresh">("");
  let scanCancelled = false;
  let opener: HTMLElement | null = null; // gets the focus back at the end

  const name = $derived(accountName(accounts, acctId));
  const running = $derived(convertingAccount(accounts));
  const runningName = $derived(running ? accountName(accounts, running.id) : "");
  const checked = $derived(accounts.find((a) => a.id === acctId)?.switchDone ?? 0);

  const send = (cmd: string) => App.SetSyncMode(modeCommand(acctId, cmd));

  // Follow a change closely while one runs; the window's own refresh is slower.
  const following = $derived(scanning || !!running);
  $effect(() => {
    if (!following) return;
    const id = setInterval(refresh, 1000);
    return () => clearInterval(id);
  });

  // choose starts a change of mode. Nothing happens to any file until the user
  // has been told what is there: the overlay opens the INSTANT the mode is
  // picked, since even a fast scan must not leave a dead gap.
  export async function choose(id: string, mode: Mode) {
    if (pending) return;
    acctId = id;
    opener = document.activeElement as HTMLElement | null;
    pending = { acct: id, mode };
    scanning = true; scanCancelled = false;
    const raw = await send(mode === "live" ? "live-scan" : "ondemand-scan");
    scanning = false;
    if (scanCancelled) return finish(); // nothing changed
    if (mode === "live") {
      const r = revertResult(raw);
      if (r.kind === "error") return finish(r.message);
      if (r.kind === "ask") { revert = r.summary; return; }
    } else {
      const r = adoptResult(raw);
      if (r.kind === "error") return finish(r.message);
      if (r.kind === "ask") { adopt = r.summary; return; }
    }
    await run(mode, "switch");
  }

  // run sends the command that makes the change. Converting carries on in the
  // background after it returns; its progress comes with the account list.
  async function run(cmd: string, kind: "switch" | "fresh") {
    working = kind;
    const err = await send(cmd);
    working = "";
    await finish(err);
  }

  // finish puts the control back to the account's real mode, with a message if
  // the change didn't go through.
  async function finish(err = "") {
    adopt = null; revert = null; fresh = null;
    await refresh();
    pending = null;
    if (err) tell({ title: "File availability" + (name ? ": " + name : ""), message: err });
  }

  async function cancelScan() {
    scanCancelled = true;
    await send("ondemand-cancel"); // stops the scan on the server too
  }
  async function decline() {
    const drop = !!adopt || fresh?.target === "ondemand";
    adopt = null; revert = null; fresh = null;
    if (drop) await send("ondemand-cancel"); // drops the held plan
    await finish();
  }
  async function stopRunning(a: AccountEntry) {
    working = "switch";
    // Stopping a conversion to virtual files is going back to live files: what
    // is converted is unmounted in place, the rest was never touched.
    const err = await App.SetSyncMode(modeCommand(a.id, a.switching === "revert" ? "revert-cancel" : "live"));
    await refresh();
    working = "";
    if (err) tell({ title: "File availability", message: err });
  }

  // The control is disabled while a change is under way, so the focus goes back
  // to it only once every dialog has gone and it can take it.
  const busy = $derived(!!pending || !!working || !!running);
  $effect(() => {
    if (busy || !opener) return;
    const el = opener;
    tick().then(() => {
      if (el.isConnected && document.activeElement === document.body) el.focus();
      opener = null;
    });
  });

  // One dialog at a time, focused when it opens and keeping Tab inside it.
  function modal(box: HTMLElement) {
    const buttons = () => [...box.querySelectorAll<HTMLButtonElement>("button:not(:disabled)")];
    (box.querySelector<HTMLElement>("[data-focus]") ?? box).focus();
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Tab") return;
      const b = buttons();
      if (!b.length) { e.preventDefault(); return; }
      const first = b[0], last = b[b.length - 1], at = document.activeElement;
      if (e.shiftKey && (at === first || at === box)) { e.preventDefault(); last.focus(); }
      else if (!e.shiftKey && at === last) { e.preventDefault(); first.focus(); }
    };
    box.addEventListener("keydown", onKey);
    return { destroy() { box.removeEventListener("keydown", onKey); } };
  }
  // Escape says no to a question. It never stops work that is under way.
  function onKey(e: KeyboardEvent) {
    if (e.key === "Escape" && !working && (adopt || revert || fresh)) { e.preventDefault(); decline(); }
  }
  const n = (x: number) => (x || 0).toLocaleString();
</script>

<svelte:window onkeydown={onKey} />

{#snippet who(label: string)}{#if label}<p class="who">Account: <b>{label}</b></p>{/if}{/snippet}

{#if working}
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">{working === "fresh" ? "Starting fresh…" : "Switching…"}</h2>
      {@render who(name)}
      <p class="hint" role="status">{working === "fresh"
        ? `Clearing the folder and switching over. This can take a while for large folders. Leave ${brandName} running.`
        : "Restarting this account with its new setting."}</p>
    </div>
  </div>
{:else if fresh}
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">{fresh.target === "ondemand" ? "Delete the local copies?" : "Clear the folder and re-download?"}</h2>
      {@render who(name)}
      {#if fresh.target === "ondemand"}
        <p class="hint">Everything in <b>{fresh.dir}</b> ({n(fresh.total)} files) is removed from this PC and becomes online-only. Your synced-folder setup is cleared too. Your files on the server are untouched and download when you open them.</p>
        {#if fresh.localOnly}<p class="hint danger"><b>{n(fresh.localOnly)}</b> files aren’t on your server yet. Deleting them here loses them <b>forever</b>.</p>{/if}
        {#if fresh.changed}<p class="hint danger"><b>{n(fresh.changed)}</b> files have local changes that differ from the server. Those changes are discarded.</p>{/if}
      {:else}
        <p class="hint">Everything in <b>{fresh.dir}</b> is removed from this PC and your synced-folder setup is cleared. You pick what to sync again afterwards. Your files on the server are untouched.</p>
        <p class="hint danger">Anything in this folder that never reached the server is lost <b>forever</b>.</p>
      {/if}
      <div class="btns">
        <button class="danger" onclick={() => run(fresh!.target === "ondemand" ? "ondemand-fresh" : "live-fresh", "fresh")}>Delete and start fresh</button>
        <button class="primary" data-focus onclick={decline}>Go back</button>
      </div>
    </div>
  </div>
{:else if revert}
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">Switch back to normal files?</h2>
      {@render who(name)}
      <p class="hint">Your files in <b>{revert.dir}</b> go back to being ordinary files, in place.</p>
      <ul class="hint">
        {#if revert.hydrated}<li><b>{n(revert.hydrated)}</b> {revert.hydrated === 1 ? "is" : "are"} on this PC: converted back instantly, nothing transferred.</li>{/if}
        {#if revert.dehydrated}<li><b>{n(revert.dehydrated)}</b> {revert.dehydrated === 1 ? "is" : "are"} online-only. {revert.dehydrated === 1 ? "It'll" : "They'll"} download through normal syncing after the switch ({fmtBytes(revert.downloadBytes)}).</li>{/if}
        {#if revert.unopened}<li><b>{n(revert.unopened)}</b> {revert.unopened === 1 ? "folder" : "folders"} you haven't opened yet will download as well ({revert.unopenedBytes < 0 ? "size not known" : "up to " + fmtBytes(revert.unopenedBytes)}).</li>{/if}
        {#if revert.ignored}<li><b>{n(revert.ignored)}</b> {revert.ignored === 1 ? "is" : "are"} online-only in folders that normal syncing skips (your exclusions, such as node_modules). {revert.ignored === 1 ? "It stays" : "They stay"} on the server and won't download.</li>{/if}
        {#if revert.unsynced}<li><b>{n(revert.unsynced)}</b> {revert.unsynced === 1 ? "is" : "are"} online-only and no sync folder covers {revert.unsynced === 1 ? "it, so it" : "them, so they"} won't download. {revert.unsynced === 1 ? "It stays" : "They stay"} on the server.</li>{/if}
      </ul>
      {#if revert.folders}
        <p class="hint">This account's sync folders are restored automatically.</p>
      {:else}
        <p class="hint">No sync folder is set up for this account, so nothing will sync after the switch until you add one (Add folder, on its page).</p>
      {/if}
      <div class="btns">
        <button class="primary" data-focus onclick={() => run("live-revert", "switch")}>Switch to normal files</button>
        <button onclick={() => { fresh = freshFromRevert(revert!); revert = null; }}>Start fresh…</button>
        <button onclick={decline}>Cancel</button>
      </div>
    </div>
  </div>
{:else if adopt}
  <!-- Confirm before touching a folder that already holds files: the scan
       changed nothing, so cancelling here is free. -->
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">Keep the files already in this folder?</h2>
      {@render who(name)}
      <p class="hint">There are already files in <b>{adopt.dir}</b>. {brandName} can keep them where they are instead of downloading everything again.</p>
      <ul class="hint">
        {#if adopt.keep}<li><b>{n(adopt.keep)}</b> already {adopt.keep === 1 ? "matches" : "match"} your server: kept on this PC, nothing re-downloaded.</li>{/if}
        {#if adopt.replace}<li><b>{n(adopt.replace)}</b> {adopt.replace === 1 ? "is an online-only leftover" : "are online-only leftovers"} from another client: replaced with {adopt.replace === 1 ? `a ${brandName} placeholder` : `${brandName} placeholders`}.</li>{/if}
        {#if adopt.upload}<li><b>{n(adopt.upload)}</b> {adopt.upload === 1 ? "isn’t" : "aren’t"} on your server yet: uploaded.</li>{/if}
        {#if adopt.conflict}<li><b>{n(adopt.conflict)}</b> {adopt.conflict === 1 ? "differs" : "differ"} from your server: both versions kept (your copy is uploaded as a “conflicted copy”).</li>{/if}
      </ul>
      {#if adopt.uploadBytes}<p class="hint">Upload size: {fmtBytes(adopt.uploadBytes)}</p>{/if}
      <div class="btns">
        <button class="primary" data-focus onclick={() => run("ondemand-adopt", "switch")}>Keep my files</button>
        <button onclick={() => { fresh = freshFromAdopt(adopt!); adopt = null; }}>Start fresh…</button>
        <button onclick={decline}>Cancel</button>
      </div>
    </div>
  </div>
{:else if scanning}
  <!-- Blocks the window for the whole crawl: without this, a multi-minute
       scan behind a small hint line reads as "the switch did nothing". -->
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">Checking your files…</h2>
      {@render who(name)}
      <p class="hint">{brandName} is comparing what is in the folder with your server before switching. On a large account this can take several minutes. Nothing is changed until you confirm.</p>
      <p class="hint"><b>{n(checked)}</b> folders checked so far</p>
      <div class="btns"><button data-focus onclick={cancelScan}>Cancel</button></div>
    </div>
  </div>
{:else if running}
  <!-- Driven purely by the account list, so it shows whichever call started
       the change, a restart picking a conversion up again included. -->
  <div class="modalback">
    <div class="modalbox" role="dialog" aria-modal="true" aria-labelledby="ms-title" tabindex="-1" use:modal>
      <h2 id="ms-title">{running.switching === "revert" ? "Converting your files back…" : "Converting your files…"}</h2>
      {@render who(runningName)}
      <p class="hint">{running.switching === "revert"
        ? `Leave ${brandName} running until this finishes. Your files stay usable throughout.`
        : `${brandName} is adopting the files already in the folder as virtual files. You can keep using your computer; just leave ${brandName} running until this finishes.`}</p>
      <progress aria-label="Files converted" max={running.switchTotal || 1} value={running.switchDone}></progress>
      <p class="hint"><b>{n(running.switchDone)}</b> of <b>{n(running.switchTotal)}</b> files</p>
      <div class="btns">
        <button data-focus onclick={() => stopRunning(running)}>{running.switching === "revert" ? "Cancel and stay on virtual files" : "Cancel and switch back"}</button>
      </div>
    </div>
  </div>
{/if}

<style>
  .modalback { position: fixed; inset: 0; background: var(--scrim); display: flex;
               align-items: center; justify-content: center; z-index: 50; }
  .modalbox { max-width: 360px; width: 90%; max-height: 90%; overflow-y: auto; box-sizing: border-box; padding: 12px;
              border: 1px solid var(--border); background: var(--panel); color: var(--fg); border-radius: 8px;
              box-shadow: 0 10px 40px var(--shadow); outline: none; }
  h2 { font-size: 13px; font-weight: 400; margin: 0 0 8px; }
  .hint, .who { color: var(--fg2); font-size: 12px; margin: 0 0 12px; overflow-wrap: anywhere; }
  .danger { color: var(--danger); }
  progress { width: 100%; height: 6px; margin: 0 0 6px; accent-color: var(--accent); }
  .btns { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 10px; }
  button { font-size: 13px; padding: 7px 12px; border: 1px solid var(--border-2); border-radius: 6px;
           background: var(--bg); color: var(--fg); cursor: pointer; }
  button.danger { color: var(--danger); }
  button.primary { padding: 7px 14px; border-color: var(--accent); background: var(--accent); color: var(--on-accent); }
  button.primary:hover { background: var(--accent-dark); }
  button:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
</style>
