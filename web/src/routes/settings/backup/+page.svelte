<script lang="ts">
  import { toast } from '#lib/stores/toast.ts';
  import { syncLiveSession } from '#lib/stores/liveSession.ts';
  import { t, i18n, locale } from '#lib/i18n/index.svelte.ts';
  import { getApiBase, getBearerToken, jobsApi } from '#lib/api.ts';
  import { fetchHere } from '#lib/serverProof.ts';
  import { saveBlob } from '#lib/fileDownload.ts';

  // Build the request shape api.ts would use for an admin endpoint:
  // bearer header for native, same-origin cookie for browser. The
  // backup flows can't go through `api.ts`'s wrapper because they
  // need direct Response access (binary Blob for download, raw form
  // upload for restore). authedFetch keeps the same auth contract
  // without the parsing layer.
  function authedFetch(path: string, init: RequestInit = {}): Promise<Response> {
    const token = getBearerToken();
    const base = getApiBase();
    const headers = new Headers(init.headers ?? {});
    if (token) headers.set('Authorization', `Bearer ${token}`);
    headers.set('Accept-Language', locale());
    const sameOrigin = base.startsWith('/');
    return fetchHere(base + path, {
      ...init,
      headers,
      credentials: sameOrigin ? 'same-origin' : 'omit',
    });
  }

  type RestoreResult = {
    dump_version?: number;
    server_version?: number;
    migrated?: boolean;
    migrate_error?: string;
    forced?: boolean;
  };

  let restoring = false;
  let downloading = false;
  let confirmText = '';
  let fileInput: HTMLInputElement;
  let pickedName = '';
  let lastResult: RestoreResult | null = null;
  let restoreError = '';
  let lastDownloadedVersion: number | null = null;
  // Set when the server refuses a restore because the dump is from a newer
  // build. Lets the operator click "Restore anyway" to retry with ?force=true.
  let pendingForce: { dump: number; server: number; message: string } | null = null;
  // Step-up re-authentication for restore: the server requires the admin's
  // password (and TOTP code, if 2FA is enabled) to authorize a database wipe.
  let restorePassword = '';
  let restoreTotp = '';
  // Step-up for download: a dump holds every password hash and encrypted
  // secret, so the server mints a one-time download ticket only after the
  // admin re-proves their password (and code, with 2FA).
  let downloadPassword = '';
  let downloadTotp = '';

  // Backup is fetched (not a plain <a download>) so a JSON error body
  // from the server surfaces as a toast instead of being silently saved
  // as a corrupt .dump file. First the password step-up mints a one-time
  // ticket (valid for a minute, for this admin only); the GET spends it.
  async function download() {
    downloading = true;
    try {
      const tr = await authedFetch('/admin/backup/ticket', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ password: downloadPassword, totp_code: downloadTotp }),
      });
      const tj = await tr.json().catch(() => null);
      if (!tr.ok || !tj?.data?.ticket) {
        throw new Error(tj?.error?.message ?? `HTTP ${tr.status}`);
      }
      const resp = await authedFetch('/admin/backup?ticket=' + encodeURIComponent(tj.data.ticket));
      if (!resp.ok) {
        const json = await resp.json().catch(() => null);
        throw new Error(json?.error?.message ?? `HTTP ${resp.status}`);
      }
      const v = resp.headers.get('X-OnScreen-Schema-Version');
      lastDownloadedVersion = v ? Number(v) : null;
      const blob = await resp.blob();
      const cd = resp.headers.get('Content-Disposition') ?? '';
      const m = cd.match(/filename="([^"]+)"/);
      const filename = m ? m[1] : 'onscreen-backup.dump';
      // Revokes the object URL after the download has started, not as
      // click() returns (some browsers start it later).
      saveBlob(blob, filename);
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('settings.backup.backupFailed'));
    } finally {
      downloading = false;
      // The code is single-use and the ticket is spent either way.
      downloadPassword = '';
      downloadTotp = '';
    }
  }

  function onPick(e: Event) {
    const f = (e.target as HTMLInputElement).files?.[0];
    pickedName = f ? f.name : '';
    lastResult = null;
    restoreError = '';
    pendingForce = null;
  }

  async function doRestore(force: boolean) {
    const f = fileInput?.files?.[0];
    if (!f) { toast.error(t('settings.backup.pickFirst')); return; }
    if (f.size > 2 ** 31) { restoreError = t('settings.backup.tooLarge'); return; }
    if (confirmText !== 'RESTORE') { toast.error(t('settings.backup.typeToConfirm', { word: 'RESTORE' })); return; }
    // Password is verified server-side (step-up re-auth). It is not hard-required
    // here because a federated (SSO/LDAP) admin has no local password — the
    // server allows those through the admin + CSRF gate. A password admin who
    // leaves it blank is refused by the server with a clear error.
    restoring = true;
    lastResult = null;
    restoreError = '';
    // No polling until the admin leaves this page. A poll that waited for the
    // restore could learn that the sign-in isn't in the backup, and the sign-in
    // page would replace the result.
    syncLiveSession(null);
    try {
      // The server turns away someone who isn't signed in any more (after a
      // restore, for one) before it has read the file, and all the browser sees
      // of that is a broken connection. This call renews the sign-in, or leads
      // to the sign-in page. If it fails otherwise, the restore may be the cure.
      if (!(await jobsApi.get().catch(() => true))) return;
      const fd = new FormData();
      fd.append('file', f);
      // Step-up re-auth — the server verifies these before wiping the database.
      fd.append('password', restorePassword);
      if (restoreTotp) fd.append('totp_code', restoreTotp);
      const path = '/admin/restore' + (force ? '?force=true' : '');
      const resp = await authedFetch(path, {
        method: 'POST',
        body: fd,
      });
      const json = await resp.json().catch(() => null);
      if (resp.status === 409 && json?.error?.code === 'DUMP_NEWER_THAN_SERVER') {
        // Surface the override path instead of just toasting.
        const detail = json?.error?.message ?? 'Dump is from a newer server.';
        const m = detail.match(/v(\d+).*v(\d+)/);
        pendingForce = {
          dump: m ? Number(m[1]) : 0,
          server: m ? Number(m[2]) : 0,
          message: detail,
        };
        return;
      }
      pendingForce = null;
      const data = json?.data;
      // An older server, behind the desktop app, calls a failed restore a 200 too.
      const failed = json?.error?.message ?? (data?.exit_error && `pg_restore: ${data.exit_error} ${data.stderr ?? ''}`);
      if (failed || !data) {
        // Without JSON it isn't OnScreen's answer, but that of a proxy that has
        // waited long enough, or wants a sign-in of its own.
        const lost = !json && (resp.ok || resp.status >= 502);
        restoreError = lost ? t('settings.backup.connectionLost') : failed || `HTTP ${resp.status}`;
        return;
      }
      lastResult = data;
      if (lastResult?.migrate_error) {
        toast.error(t('settings.backup.migrationsFailedToast'));
      } else if (lastResult?.migrated) {
        toast.success(t('settings.backup.completeMigrated', { version: String(lastResult.server_version) }));
      } else {
        toast.success(t('settings.backup.complete'));
      }
    } catch {
      restoreError = t('settings.backup.connectionLost');
    } finally {
      restoring = false;
      // Preserve the typed confirmation and credentials while a force-retry is
      // pending (409 dump-newer) so "Restore anyway" can reuse them; clear only
      // on a terminal outcome.
      if (!pendingForce) {
        confirmText = '';
        restorePassword = '';
        restoreTotp = '';
      }
    }
  }

  const restore = () => doRestore(false);
  const restoreForced = () => doRestore(true);
</script>

<svelte:head><title>{$i18n('settings.backup.pageTitle')}</title></svelte:head>

<div class="wrap">
  <section>
    <h2>{$i18n('settings.backup.backupTitle')}</h2>
    <p class="hint">
      {#each $i18n.rich('settings.backup.backupHint', { suffix: '-vN.dump' }) as seg}{#if seg.param === 'suffix'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
    </p>
    <p class="hint">{$i18n('settings.backup.downloadStepUp')}</p>
    <div class="row">
      <label>
        {$i18n('settings.backup.confirmPassword')} <span class="muted">{$i18n('settings.backup.passwordSso')}</span>
        <input
          type="password"
          bind:value={downloadPassword}
          placeholder={$i18n('settings.backup.passwordPlaceholder')}
          autocomplete="current-password"
          disabled={downloading}
        />
      </label>
    </div>
    <div class="row">
      <label>
        {$i18n('settings.backup.totp')} <span class="muted">{$i18n('settings.backup.totpOnlyIf')}</span>
        <input
          type="text"
          bind:value={downloadTotp}
          placeholder="123456"
          inputmode="text"
          autocomplete="one-time-code"
          disabled={downloading}
        />
      </label>
    </div>
    <button class="btn btn-primary" on:click={download} disabled={downloading}>
      {downloading ? $i18n('settings.backup.preparing') : $i18n('settings.backup.download')}
    </button>
    {#if lastDownloadedVersion !== null}
      <div class="row picked">{#each $i18n.rich('settings.backup.lastDownload', { version: `v${lastDownloadedVersion}` }) as seg}{#if seg.param === 'version'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}</div>
    {/if}
  </section>

  <section>
    <h2>{$i18n('settings.backup.restoreTitle')}</h2>
    <p class="hint">
      {#each $i18n.rich('settings.backup.restoreHint', { wiped: $i18n('settings.backup.wiped'), newer: $i18n('settings.backup.newer') }) as seg}{#if seg.param === 'wiped'}<strong>{seg.text}</strong>{:else if seg.param === 'newer'}<em>{seg.text}</em>{:else}{seg.text}{/if}{/each}
    </p>

    <div class="row">
      <input
        bind:this={fileInput}
        type="file"
        accept=".dump,application/octet-stream"
        on:change={onPick}
        disabled={restoring}
      />
    </div>
    {#if pickedName}
      <div class="row picked">{#each $i18n.rich('settings.backup.selected', { name: pickedName }) as seg}{#if seg.param === 'name'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}</div>
    {/if}

    <div class="row">
      <label>
        {#each $i18n.rich('settings.backup.typeToConfirm', { word: 'RESTORE' }) as seg}{#if seg.param === 'word'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
        <input
          type="text"
          bind:value={confirmText}
          placeholder="RESTORE"
          disabled={restoring}
        />
      </label>
    </div>

    <div class="row">
      <label>
        {$i18n('settings.backup.confirmPassword')} <span class="muted">{$i18n('settings.backup.passwordSso')}</span>
        <input
          type="password"
          bind:value={restorePassword}
          placeholder={$i18n('settings.backup.passwordPlaceholder')}
          autocomplete="current-password"
          disabled={restoring}
        />
      </label>
    </div>

    <div class="row">
      <label>
        {$i18n('settings.backup.totp')} <span class="muted">{$i18n('settings.backup.totpOnlyIf')}</span>
        <input
          type="text"
          bind:value={restoreTotp}
          placeholder="123456"
          inputmode="text"
          autocomplete="one-time-code"
          disabled={restoring}
        />
      </label>
    </div>

    <button
      class="btn btn-danger"
      disabled={restoring || !pickedName || confirmText !== 'RESTORE'}
      on:click={restore}
    >
      {restoring ? $i18n('settings.backup.restoring') : $i18n('settings.backup.restore')}
    </button>
    {#if restoring}<p class="hint running" role="status">{$i18n('settings.backup.restoringHint')}</p>{/if}

    {#if pendingForce}
      <div class="result">
        <div class="result-head">
          {#each $i18n.rich('settings.backup.mismatch', { dump: `v${pendingForce.dump}`, server: `v${pendingForce.server}` }) as seg}{#if seg.param === 'dump'}<code>{seg.text}</code>{:else if seg.param === 'server'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
        </div>
        <p class="hint" style="margin: 0.4rem 0 0.6rem;">
          {$i18n('settings.backup.mismatchHint')}
        </p>
        <button
          class="btn btn-danger"
          disabled={restoring}
          on:click={restoreForced}
        >
          {$i18n('settings.backup.restoreAnyway')}
        </button>
      </div>
    {/if}

    {#if restoreError}
      <div class="result" role="alert">{restoreError}</div>
    {/if}

    {#if lastResult}
      <div class="result" class:ok={!lastResult.migrate_error}>
        <div class="result-head">{$i18n('settings.backup.complete')}</div>
        {#if lastResult.dump_version || lastResult.server_version}
          <div class="result-head">
            {#each $i18n.rich('settings.backup.schemas', { dump: `v${lastResult.dump_version ?? '?'}`, server: `v${lastResult.server_version ?? '?'}` }) as seg}{#if seg.param === 'dump'}<code>{seg.text}</code>{:else if seg.param === 'server'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
            {#if lastResult.migrated} {$i18n('settings.backup.migratedForward')}{/if}
            {#if lastResult.forced} {$i18n('settings.backup.forced')}{/if}
          </div>
        {/if}
        {#if lastResult.migrate_error}
          <div class="result-head">
            {#each $i18n.rich('settings.backup.migrationsFailed', { error: lastResult.migrate_error }) as seg}{#if seg.param === 'error'}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
          </div>
        {/if}
      </div>
    {/if}
  </section>
</div>

<style>
  .wrap { display: flex; flex-direction: column; gap: 1.5rem; }
  section {
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1.1rem 1.25rem;
  }
  h2 { font-size: 0.95rem; margin: 0 0 0.5rem; font-weight: 600; }
  .hint { color: var(--text-secondary); font-size: 0.82rem; line-height: 1.5; margin: 0 0 1rem; }
  .hint strong { color: var(--error); }
  .running { margin: 0.75rem 0 0; }
  .muted { color: var(--text-muted); font-weight: 400; }

  .row { margin: 0.75rem 0; }
  .row label { display: flex; flex-direction: column; gap: 0.3rem; font-size: 0.82rem; color: var(--text-secondary); }
  .row input[type="text"],
  .row input[type="password"] {
    padding: 0.48rem 0.7rem;
    border-radius: 7px;
    border: 1px solid var(--border-strong);
    background: var(--input-bg);
    color: var(--text-primary);
    font-family: inherit;
    max-width: 200px;
  }
  .row input[type="text"]:focus,
  .row input[type="password"]:focus {
    outline: none;
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-bg);
  }
  .row input[type="text"]::placeholder,
  .row input[type="password"]::placeholder { color: var(--text-muted); }
  .picked { font-size: 0.78rem; color: var(--text-muted); }
  .picked code { color: var(--text-secondary); }

  .btn {
    display: inline-block;
    padding: 0.45rem 0.9rem;
    border-radius: 7px;
    font-size: 0.8rem;
    font-weight: 600;
    border: 1px solid transparent;
    cursor: pointer;
    text-decoration: none;
    transition: background 0.15s, border-color 0.15s, color 0.15s;
  }
  .btn:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-primary {
    background: var(--accent);
    color: #fff;
  }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-danger {
    background: var(--error-bg);
    border: 1px solid var(--error);
    color: var(--error);
  }

  code {
    font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, monospace;
    font-size: 0.85em;
    background: var(--bg-hover);
    padding: 0.05rem 0.35rem;
    border-radius: 4px;
  }

  .result {
    margin-top: 1rem;
    padding: 0.75rem 1rem;
    border-radius: 7px;
    background: var(--error-bg);
    border: 1px solid var(--error);
    font-size: 0.78rem;
  }
  .result.ok {
    background: var(--success-bg);
    border-color: var(--success);
  }
  .result-head { color: var(--text-secondary); margin-bottom: 0.4rem; }
</style>
