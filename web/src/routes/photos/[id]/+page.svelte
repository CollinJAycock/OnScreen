<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import { itemApi, mediaApi, photoAlbumApi, photoPeopleApi, assetUrl, type ItemDetail, type ListItemsParams, type PhotoEXIF, type PhotoFace } from '#lib/api.ts';
  import MetadataEditor from '#lib/components/MetadataEditor.svelte';
  import AlbumPicker from '#lib/components/AlbumPicker.svelte';
  import { toast } from '#lib/stores/toast.ts';
  import { capabilities } from '#lib/stores/capabilities.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';
  import { loadMapSelection } from '#lib/photoMap.ts';
  import { loadMemorySelection, originalFile, photoImageUrl, isRawPath } from '#lib/photos.ts';
  import {
    contextKey,
    photoViewerHref,
    viewerCloseHref,
    viewerContextFromURL,
    withListPosition,
    type PhotoViewerContext,
  } from '#lib/photoViewerContext.ts';
  import { edgeFetch, mergeEdge, windowForPhoto, type ListWindow, type PageFetcher } from '#lib/photoNeighbours.ts';

  let item: ItemDetail | null = null;
  let exif: PhotoEXIF | null = null;
  let loading = true;
  let error = '';
  let isAdmin = false;
  let editMetadataOpen = false;

  // Faces on this photo (detected by the opt-in face-detection task, named
  // by hand). Boxes show while the pointer is over the photo, or always
  // when "Faces" is on; names show on hover.
  let faces: PhotoFace[] = [];
  let canEditFaces = false;
  let showFaces = false;
  let editingFace: PhotoFace | null = null;
  let faceName = '';
  let faceSaving = false;
  let peopleNames: string[] = [];
  let peopleLoadedFor = '';

  // "Download original": the RAW of a RAW + JPEG pair, else the photo's file.
  $: original = originalFile(item?.files);

  // Sibling photos for prev/next nav: the library's photos, or the album's /
  // the map spot's when the viewer was opened from there (?album= / ?map=,
  // see #lib/photoViewerContext). siblingsKey names the list loaded. A
  // library or a person is a paged listing: siblings is then a bounded
  // window of it around the photo (listWindow, #lib/photoNeighbours).
  let siblings: { id: string }[] = [];
  let siblingsKey = '';
  let siblingIdx = -1;
  let listWindow: ListWindow | null = null;
  // Bumped per load and on destroy: neighbour fetches for a photo the viewer
  // has moved on from (or left) are dropped.
  let loadGen = 0;

  let albumPickerOpen = false;
  let removing = false;

  let showInfo = false;
  let zoom = 1;
  let panX = 0;
  let panY = 0;
  let dragStartX = 0;
  let dragStartY = 0;
  let isDragging = false;

  // Slideshow state — auto-advances every SLIDESHOW_MS until user stops it
  // or runs off the end. UI hides while slideshow is running.
  let slideshow = false;
  const SLIDESHOW_MS = 4000;
  let slideTimer: ReturnType<typeof setTimeout> | null = null;

  $: id = $page.params.id!;
  $: ctx = viewerContextFromURL($page.url);
  $: prevPhoto = siblingIdx > 0 ? siblings[siblingIdx - 1] : null;
  $: nextPhoto = siblingIdx >= 0 && siblingIdx < siblings.length - 1 ? siblings[siblingIdx + 1] : null;
  // "12 / 340": the place in the whole listing for a windowed list.
  $: counterPos = listWindow ? listWindow.offset + siblingIdx + 1 : siblingIdx + 1;
  $: counterTotal = listWindow ? Math.max(listWindow.total, listWindow.offset + siblings.length) : siblings.length;

  async function load(currentId: string) {
    const gen = ++loadGen;
    loading = true;
    error = '';
    exif = null;
    item = null;
    faces = [];
    editingFace = null;
    resetZoom();
    try {
      const fresh = await itemApi.get(currentId);
      if (gen !== loadGen) return;
      item = fresh;
      // EXIF is optional — 404 just means no EXIF block on this image.
      itemApi.exif(currentId).then(e => { if (id === currentId) exif = e; }).catch(() => {});
      // Faces are optional too (older servers have no face endpoint).
      photoPeopleApi.itemFaces(currentId).then(r => {
        if (id !== currentId) return;
        faces = r?.faces ?? [];
        canEditFaces = !!r?.can_edit;
      }).catch(() => {});
    } catch (e: unknown) {
      if (gen === loadGen) error = e instanceof Error ? e.message : t('photos.viewer.loadFailed');
    } finally {
      if (gen === loadGen) loading = false;
    }
    // The photo is up; its neighbours follow.
    if (gen === loadGen && item) void loadNeighbours(currentId, item.library_id, gen);
  }

  // Previous / Next for the photo on screen. A failed fetch keeps the
  // current list (it shouldn't strand the nav).
  async function loadNeighbours(currentId: string, libraryId: string, gen: number) {
    const c = ctx;
    if (c.kind === 'album' || c.kind === 'map' || c.kind === 'memory') {
      // One bounded list, loaded whenever the context changed or the photo
      // isn't in it.
      const key = contextKey(c, libraryId);
      if (key === siblingsKey && siblings.some(s => s.id === currentId)) {
        siblingIdx = siblings.findIndex(s => s.id === currentId);
        return;
      }
      const next = await loadSiblings(c, currentId);
      if (gen !== loadGen) return;
      if (next || c.kind === 'album') {
        if (next) {
          siblings = next;
          siblingsKey = key;
          listWindow = null;
        }
        siblingIdx = siblings.findIndex(s => s.id === currentId);
        return;
      }
      // A map spot or memory whose list is gone (or doesn't hold this
      // photo): walk the library instead.
    }
    const listCtx: PhotoViewerContext = c.kind === 'library' || c.kind === 'person' ? c : { kind: 'library' };
    const key = contextKey(listCtx, libraryId);
    const fetchPage = pageFetcher(listCtx, libraryId);
    let w = listWindow?.key === key ? listWindow : null;
    let idx = w ? w.ids.indexOf(currentId) : -1;
    if (!w || idx < 0) {
      const pos = listCtx.kind === 'library' || listCtx.kind === 'person' ? listCtx.pos : undefined;
      // No known position in the library (opened from a hub row, search, a
      // link): ask the server where the photo sits in the grid's listing.
      // Failing that, one first page — and none again when this listing's
      // is already loaded without the photo (it has no neighbours here).
      const locate = listCtx.kind === 'library' && pos === undefined && libraryId
        ? () => mediaApi.itemPosition(libraryId, currentId, listParams(listCtx))
        : undefined;
      let next: ListWindow | null;
      try {
        next = await windowForPhoto(key, fetchPage, w, pos, locate);
      } catch {
        return;
      }
      if (gen !== loadGen) return;
      if (!next) {
        siblingIdx = -1;
        return;
      }
      w = next;
      idx = w.ids.indexOf(currentId);
    }
    showWindow(w, idx);
    // Close to an edge: fetch the next page there now, so Next / Previous
    // (and the slideshow) don't run out.
    const edge = edgeFetch(w, idx);
    if (!edge) return;
    try {
      const page = await fetchPage(edge.offset, edge.limit);
      if (gen !== loadGen || listWindow !== w) return;
      const merged = mergeEdge(w, edge.side, edge.offset, page);
      showWindow(merged, merged.ids.indexOf(currentId));
    } catch { /* keep the window we have */ }
  }

  function showWindow(w: ListWindow, idx: number) {
    listWindow = w;
    siblings = w.ids.map(sid => ({ id: sid }));
    siblingsKey = w.key;
    siblingIdx = idx;
  }

  // The paged listings (a person's photos, else the library), fetched a
  // window at a time.
  function pageFetcher(c: PhotoViewerContext, libraryId: string): PageFetcher {
    if (c.kind === 'person') {
      return (offset, limit) => photoPeopleApi.personItems(c.personId, limit, offset);
    }
    const params = listParams(c);
    return (offset, limit) => mediaApi.listItems(libraryId, limit, offset, params);
  }

  // The library listing's sort and filters: the grid's, or a photo
  // library's default (taken_at desc, matching browse order).
  function listParams(c: PhotoViewerContext): ListItemsParams {
    return (c.kind === 'library' ? c.params : undefined) ?? { sort: 'taken_at', sort_dir: 'desc' };
  }

  // An album's, a map spot's or a memory's photos. null: a failed album
  // load (the current list stays; it shouldn't strand the nav), or no
  // remembered map / memory list holding this photo.
  async function loadSiblings(c: PhotoViewerContext, currentId: string): Promise<{ id: string }[] | null> {
    try {
      if (c.kind === 'album') {
        return (await photoAlbumApi.items(c.albumId)).items;
      }
      if (c.kind === 'map') {
        // The photos listed at the map spot this one was opened from.
        const sel = loadMapSelection();
        if (sel && sel.libraryId === c.libraryId && sel.ids.includes(currentId)) {
          return sel.ids.map(sid => ({ id: sid }));
        }
      }
      if (c.kind === 'memory') {
        // The memory's photos, remembered when it was opened.
        const ids = loadMemorySelection(c.key);
        if (ids && ids.includes(currentId)) return ids.map(sid => ({ id: sid }));
      }
      return null;
    } catch {
      return null;
    }
  }

  function go(p: { id: string } | null) {
    if (!p) return;
    // In a windowed listing the next photo's position travels with it, so a
    // reload (or the window moving on) finds its neighbours again.
    const i = listWindow ? listWindow.ids.indexOf(p.id) : -1;
    goto(photoViewerHref(p.id, i >= 0 && listWindow ? withListPosition(ctx, listWindow.offset + i) : ctx));
  }

  // Always escape to where the viewer was opened from (the library, album or
  // map) — per-photo navigations push history entries, so history.back()
  // would just step to the previous photo instead of leaving the viewer.
  function close() {
    goto(viewerCloseHref(ctx, item?.library_id));
  }

  // Album context only: take this photo out of the album, then move on to
  // the next one (or back to the album when it was the last).
  async function removeFromAlbum() {
    if (ctx.kind !== 'album' || !item || removing) return;
    const albumId = ctx.albumId;
    const photoId = item.id;
    removing = true;
    try {
      await photoAlbumApi.removeItem(albumId, photoId);
      toast.success(t('photos.viewer.removedFromAlbum'));
      const idx = siblings.findIndex(s => s.id === photoId);
      const nextPhoto = idx >= 0 ? (siblings[idx + 1] ?? siblings[idx - 1] ?? null) : null;
      siblings = siblings.filter(s => s.id !== photoId);
      if (nextPhoto) go(nextPhoto);
      else close();
    } catch (e: unknown) {
      toast.error(e instanceof Error && e.message ? e.message : t('photos.viewer.removeFromAlbumFailed'));
    } finally {
      removing = false;
    }
  }

  // ── Faces ────────────────────────────────────────────────────────────────
  // Matching is manual: a detected face is named here (or on the People
  // page). A name the library already has joins that person.

  async function loadPeopleNames() {
    if (!item || peopleLoadedFor === item.library_id) return;
    peopleLoadedFor = item.library_id;
    try {
      peopleNames = (await photoPeopleApi.people(item.library_id)).map(p => p.name);
    } catch {
      peopleNames = [];
    }
  }

  function openFace(f: PhotoFace) {
    if (!canEditFaces) {
      if (f.person_id) goto(`/photos/people/${encodeURIComponent(f.person_id)}`);
      return;
    }
    editingFace = f;
    faceName = f.person_name ?? '';
    void loadPeopleNames();
  }

  async function saveFace() {
    if (!editingFace || faceSaving) return;
    faceSaving = true;
    try {
      const updated = await photoPeopleApi.nameFace(editingFace.id, faceName.trim());
      faces = faces.map(f => (f.id === updated.id ? { ...f, person_id: updated.person_id, person_name: updated.person_name } : f));
      if (updated.person_name && !peopleNames.includes(updated.person_name)) {
        peopleNames = [...peopleNames, updated.person_name];
      }
      editingFace = null;
    } catch (e: unknown) {
      toast.error(e instanceof Error && e.message ? e.message : t('photos.people.nameFailed'));
    } finally {
      faceSaving = false;
    }
  }

  async function removeFace() {
    if (!editingFace || faceSaving) return;
    faceSaving = true;
    try {
      await photoPeopleApi.deleteFace(editingFace.id);
      const gone = editingFace.id;
      faces = faces.filter(f => f.id !== gone);
      editingFace = null;
    } catch (e: unknown) {
      toast.error(e instanceof Error && e.message ? e.message : t('photos.people.removeFaceFailed'));
    } finally {
      faceSaving = false;
    }
  }

  $: namedPeople = faces.filter(f => f.person_id && f.person_name);
  $: unnamedCount = faces.filter(f => !f.person_id).length;

  function clearSlideTimer() {
    if (slideTimer) { clearTimeout(slideTimer); slideTimer = null; }
  }

  function scheduleNextSlide() {
    clearSlideTimer();
    if (!slideshow) return;
    slideTimer = setTimeout(() => {
      if (!slideshow) return;
      if (nextPhoto) go(nextPhoto);
      else slideshow = false;
    }, SLIDESHOW_MS);
  }

  function toggleSlideshow() {
    slideshow = !slideshow;
    if (slideshow) {
      resetZoom();
      showInfo = false;
      scheduleNextSlide();
    } else {
      clearSlideTimer();
    }
  }

  function resetZoom() {
    zoom = 1;
    panX = 0;
    panY = 0;
  }

  function zoomIn() { zoom = Math.min(zoom * 1.5, 8); }
  function zoomOut() {
    zoom = Math.max(zoom / 1.5, 1);
    if (zoom === 1) { panX = 0; panY = 0; }
  }

  function onWheel(e: WheelEvent) {
    e.preventDefault();
    if (e.deltaY < 0) zoomIn();
    else zoomOut();
  }

  function onDblClick() {
    if (zoom === 1) zoom = 2;
    else resetZoom();
  }

  function onMouseDown(e: MouseEvent) {
    if (zoom === 1) return;
    isDragging = true;
    dragStartX = e.clientX - panX;
    dragStartY = e.clientY - panY;
  }
  function onMouseMove(e: MouseEvent) {
    if (!isDragging) return;
    panX = e.clientX - dragStartX;
    panY = e.clientY - dragStartY;
  }
  function onMouseUp() { isDragging = false; }

  // Touch swipe nav (when not zoomed) + pan (when zoomed).
  let touchStartX = 0;
  let touchStartY = 0;
  let touchStartTime = 0;
  let initialDistance = 0;
  let initialZoom = 1;

  function distance(t: TouchList): number {
    if (t.length < 2) return 0;
    const dx = t[0].clientX - t[1].clientX;
    const dy = t[0].clientY - t[1].clientY;
    return Math.hypot(dx, dy);
  }

  function onTouchStart(e: TouchEvent) {
    if (e.touches.length === 2) {
      initialDistance = distance(e.touches);
      initialZoom = zoom;
      return;
    }
    touchStartX = e.touches[0].clientX;
    touchStartY = e.touches[0].clientY;
    touchStartTime = Date.now();
    if (zoom > 1) {
      dragStartX = touchStartX - panX;
      dragStartY = touchStartY - panY;
    }
  }

  function onTouchMove(e: TouchEvent) {
    if (e.touches.length === 2 && initialDistance > 0) {
      e.preventDefault();
      const d = distance(e.touches);
      zoom = Math.max(1, Math.min(8, initialZoom * (d / initialDistance)));
      if (zoom === 1) { panX = 0; panY = 0; }
      return;
    }
    if (zoom > 1) {
      e.preventDefault();
      panX = e.touches[0].clientX - dragStartX;
      panY = e.touches[0].clientY - dragStartY;
    }
  }

  function onTouchEnd(e: TouchEvent) {
    if (zoom > 1) return; // pan ended
    if (e.changedTouches.length === 0) return;
    const dx = e.changedTouches[0].clientX - touchStartX;
    const dy = e.changedTouches[0].clientY - touchStartY;
    const dt = Date.now() - touchStartTime;
    // Horizontal swipe — short, mostly horizontal, fast.
    if (dt < 500 && Math.abs(dx) > 60 && Math.abs(dx) > Math.abs(dy) * 1.5) {
      if (dx < 0) go(nextPhoto);
      else go(prevPhoto);
    }
  }

  function onKey(e: KeyboardEvent) {
    // Leave keys alone while a dialog is open or the user is typing (an album
    // name, the metadata editor): "i", Space and Escape belong to the field.
    // defaultPrevented covers the album dialog's own Escape when its window
    // listener ran first and has already closed it.
    if (albumPickerOpen || editMetadataOpen || e.defaultPrevented) return;
    if (editingFace && e.key === 'Escape') { editingFace = null; return; }
    const t = e.target as HTMLElement | null;
    if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable)) return;
    if (e.key === 'ArrowLeft') { e.preventDefault(); go(prevPhoto); }
    else if (e.key === 'ArrowRight') { e.preventDefault(); go(nextPhoto); }
    else if (e.key === 'Escape') {
      if (slideshow) { slideshow = false; clearSlideTimer(); }
      else if (showInfo) { showInfo = false; }
      else close();
    }
    else if (e.key === 'i' || e.key === 'I') { showInfo = !showInfo; }
    else if (e.key === 'f' || e.key === 'F') { showFaces = !showFaces; }
    else if (e.key === '+' || e.key === '=') { e.preventDefault(); zoomIn(); }
    else if (e.key === '-') { e.preventDefault(); zoomOut(); }
    else if (e.key === '0') { resetZoom(); }
    else if (e.key === ' ') { e.preventDefault(); toggleSlideshow(); }
  }

  onMount(() => {
    const raw = localStorage.getItem('onscreen_user');
    if (!raw) { goto('/login'); return; }
    try { isAdmin = !!JSON.parse(raw)?.is_admin; } catch { /* keep false */ }
    lastId = id;
    load(id);
    mounted = true;
    window.addEventListener('keydown', onKey);
    // Opened as a slideshow (a memory's Play button).
    if ($page.url.searchParams.get('slideshow') === '1') {
      slideshow = true;
      scheduleNextSlide();
    }
  });
  onDestroy(() => {
    loadGen++; // drop any neighbour fetch still on the wire
    window.removeEventListener('keydown', onKey);
    clearSlideTimer();
  });

  // Reload when navigating between photos (URL changes). Reschedule slideshow
  // for the new photo so each slide gets its full dwell. onMount does the
  // first load (after the sign-in check); this block only follows later
  // changes, or every visit loaded the photo twice.
  let lastId = '';
  let mounted = false;
  $: if (mounted && id && id !== lastId) {
    lastId = id;
    load(id);
    if (slideshow) scheduleNextSlide();
  }

  function fmtTaken(s?: string): string {
    if (!s) return '';
    try { return new Date(s).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }); }
    catch { return s; }
  }
  function fmtFocal(mm?: number): string { return mm ? `${mm.toFixed(0)}mm` : ''; }
  function fmtAperture(a?: number): string { return a ? `f/${a.toFixed(1)}` : ''; }
  function fmtISO(iso?: number): string { return iso ? `ISO ${iso}` : ''; }
  function fmtGPS(lat?: number, lon?: number): string {
    if (lat == null || lon == null) return '';
    return `${lat.toFixed(4)}, ${lon.toFixed(4)}`;
  }
</script>

<svelte:head><title>{$i18n('photos.viewer.pageTitle', { title: item?.title ?? $i18n('photos.viewer.fallbackTitle') })}</title></svelte:head>

<svelte:window on:mousemove={onMouseMove} on:mouseup={onMouseUp} />

<div class="page" class:dragging={isDragging} class:slideshow-on={slideshow}>
  <header class="bar">
    <button class="icon-btn" on:click={close} title={$i18n('photos.viewer.closeTitle')} aria-label={$i18n('common.close')}>✕</button>
    <div class="title-block">
      <div class="title">{item?.title ?? ''}</div>
      {#if exif?.taken_at}
        <div class="subtitle">{fmtTaken(exif.taken_at)}</div>
      {/if}
    </div>
    <div class="bar-spacer"></div>
    <button class="icon-btn" on:click={zoomOut} disabled={zoom <= 1} title={$i18n('photos.viewer.zoomOut')}>−</button>
    <span class="zoom-pct">{Math.round(zoom * 100)}%</span>
    <button class="icon-btn" on:click={zoomIn} disabled={zoom >= 8} title={$i18n('photos.viewer.zoomIn')}>+</button>
    <button
      class="icon-btn"
      class:on={slideshow}
      on:click={toggleSlideshow}
      disabled={siblings.length < 2}
      title={$i18n('photos.viewer.slideshow')}
    >{slideshow ? '⏸' : '▶'}</button>
    <button class="icon-btn" class:on={showInfo} on:click={() => showInfo = !showInfo} title={$i18n('photos.viewer.info')}>i</button>
    {#if faces.length > 0}
      <button
        class="icon-btn"
        class:on={showFaces}
        on:click={() => showFaces = !showFaces}
        title={$i18n('photos.viewer.showFacesTitle')}
        aria-label={$i18n('photos.viewer.showFaces')}
        aria-pressed={showFaces}
      >
        <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" aria-hidden="true">
          <path d="M1.75 5V2.75a1 1 0 0 1 1-1H5M11 1.75h2.25a1 1 0 0 1 1 1V5M14.25 11v2.25a1 1 0 0 1-1 1H11M5 14.25H2.75a1 1 0 0 1-1-1V11" />
          <circle cx="8" cy="7" r="2.25" />
          <path d="M4.5 12.25c.6-1.6 2-2.5 3.5-2.5s2.9.9 3.5 2.5" />
        </svg>
      </button>
    {/if}
    {#if $capabilities?.features?.web_downloads && original?.stream_token}
      <a
        class="icon-btn"
        href={assetUrl(`/media/download/${original.id}?token=${encodeURIComponent(original.stream_token)}`)}
        title={isRawPath(`x.${original.container ?? ''}`) ? $i18n('photos.viewer.downloadOriginalFormat', { format: (original.container ?? '').toUpperCase() }) : $i18n('photos.viewer.downloadOriginal')}
        aria-label={$i18n('photos.viewer.downloadOriginal')}
      >
        <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
          <path d="M8 2v8M4.75 7 8 10.25 11.25 7M2.75 13.25h10.5" />
        </svg>
      </a>
    {/if}
    <button
      class="icon-btn"
      on:click={() => albumPickerOpen = true}
      disabled={!item}
      title={$i18n('photos.viewer.addToAlbumTitle')}
      aria-label={$i18n('photos.viewer.addToAlbum')}
    >
      <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" aria-hidden="true">
        <rect x="1.75" y="4.25" width="10" height="9.5" rx="1.5" />
        <path d="M4.25 2.25h8.5a1.5 1.5 0 0 1 1.5 1.5v7.5" />
        <path d="M6.75 6.75v4.5M4.5 9h4.5" />
      </svg>
    </button>
    {#if ctx.kind === 'album'}
      <button
        class="icon-btn"
        on:click={removeFromAlbum}
        disabled={!item || removing}
        title={$i18n('photos.viewer.removeFromAlbumTitle')}
        aria-label={$i18n('photos.album.removeFromAlbum')}
      >
        <svg viewBox="0 0 16 16" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" aria-hidden="true">
          <rect x="1.75" y="4.25" width="10" height="9.5" rx="1.5" />
          <path d="M4.25 2.25h8.5a1.5 1.5 0 0 1 1.5 1.5v7.5" />
          <path d="M4.5 9h4.5" />
        </svg>
      </button>
    {/if}
    {#if isAdmin}
      <button class="icon-btn" on:click={() => editMetadataOpen = true} title={$i18n('photos.viewer.editMetadata')} aria-label={$i18n('photos.viewer.editMetadata')}>✎</button>
    {/if}
  </header>

  {#if loading && !item}
    <div class="state">{$i18n('browse.loading')}</div>
  {:else if error}
    <div class="state error">{error}</div>
  {:else if item && item.poster_path}
    <div
      class="frame"
      on:wheel={onWheel}
      on:dblclick={onDblClick}
      on:mousedown={onMouseDown}
      on:touchstart={onTouchStart}
      on:touchmove={onTouchMove}
      on:touchend={onTouchEnd}
      role="presentation"
    >
      <div
        class="stage"
        class:faces-on={showFaces}
        style="transform: translate({panX}px, {panY}px) scale({zoom}); cursor: {zoom > 1 ? (isDragging ? 'grabbing' : 'grab') : 'zoom-in'};"
      >
        <img
          src={photoImageUrl(item)}
          alt={item.title}
          draggable="false"
        />
        {#each faces as f (f.id)}
          <button
            class="face"
            class:named={!!f.person_name}
            class:active={editingFace?.id === f.id}
            style="left:{f.x * 100}%;top:{f.y * 100}%;width:{f.w * 100}%;height:{f.h * 100}%"
            title={f.person_name ?? (canEditFaces ? $i18n('photos.viewer.nameThisPerson') : $i18n('photos.viewer.unnamed'))}
            aria-label={f.person_name ?? $i18n('photos.viewer.unnamedFace')}
            on:mousedown|stopPropagation
            on:dblclick|stopPropagation
            on:click|stopPropagation={() => openFace(f)}
          >
            <span class="face-name">{f.person_name ?? (canEditFaces ? $i18n('photos.people.whoIsThis') : $i18n('photos.viewer.unnamed'))}</span>
          </button>
        {/each}
      </div>
    </div>

    {#if editingFace}
      <form class="face-editor" on:submit|preventDefault={saveFace}>
        <label for="face-name">{$i18n('photos.people.whoIsThis')}</label>
        <!-- svelte-ignore a11y_autofocus -->
        <input
          id="face-name"
          type="text"
          list="face-people"
          maxlength="100"
          placeholder={$i18n('photos.people.namePlaceholder')}
          autocomplete="off"
          autofocus
          bind:value={faceName}
          on:keydown={(e) => { if (e.key === 'Escape') { e.preventDefault(); editingFace = null; } }}
        />
        <datalist id="face-people">
          {#each peopleNames as n}<option value={n}></option>{/each}
        </datalist>
        <div class="face-editor-actions">
          <button type="submit" class="fe-primary" disabled={faceSaving}>{faceName.trim() ? $i18n('browse.save') : $i18n('photos.viewer.clearName')}</button>
          <button type="button" class="fe-secondary" disabled={faceSaving} on:click={removeFace} title={$i18n('photos.people.notAFaceTitle')}>{$i18n('photos.people.notAFace')}</button>
          <button type="button" class="fe-secondary" on:click={() => editingFace = null}>{$i18n('browse.cancel')}</button>
        </div>
      </form>
    {/if}

    {#if prevPhoto}
      <button class="nav-btn left" on:click={() => go(prevPhoto)} title={$i18n('photos.viewer.previous')}>‹</button>
    {/if}
    {#if nextPhoto}
      <button class="nav-btn right" on:click={() => go(nextPhoto)} title={$i18n('photos.viewer.next')}>›</button>
    {/if}

    {#if siblings.length > 0 && siblingIdx >= 0}
      <div class="counter">{counterPos} / {counterTotal}</div>
    {/if}

    {#if showInfo}
      <aside class="info">
        <h3>{item.title}</h3>
        {#if exif?.taken_at}<div class="row"><span class="k">{$i18n('photos.viewer.taken')}</span><span class="v">{fmtTaken(exif.taken_at)}</span></div>{/if}
        {#if exif?.camera_make || exif?.camera_model}
          <div class="row"><span class="k">{$i18n('photos.viewer.camera')}</span><span class="v">{[exif.camera_make, exif.camera_model].filter(Boolean).join(' ')}</span></div>
        {/if}
        {#if exif?.lens_model}<div class="row"><span class="k">{$i18n('photos.viewer.lens')}</span><span class="v">{exif.lens_model}</span></div>{/if}
        {#if exif?.focal_length_mm || exif?.aperture || exif?.shutter_speed || exif?.iso}
          <div class="row">
            <span class="k">{$i18n('photos.viewer.exposure')}</span>
            <span class="v">
              {[fmtFocal(exif.focal_length_mm), fmtAperture(exif.aperture), exif.shutter_speed ? `${exif.shutter_speed}s` : '', fmtISO(exif.iso)].filter(Boolean).join(' · ')}
            </span>
          </div>
        {/if}
        {#if exif?.width && exif?.height}
          <div class="row"><span class="k">{$i18n('photos.viewer.size')}</span><span class="v">{exif.width} × {exif.height}</span></div>
        {/if}
        {#if exif?.gps_lat != null && exif?.gps_lon != null}
          <div class="row">
            <span class="k">{$i18n('photos.viewer.location')}</span>
            <span class="v">
              <a href="https://www.openstreetmap.org/?mlat={exif.gps_lat}&mlon={exif.gps_lon}#map=15/{exif.gps_lat}/{exif.gps_lon}" target="_blank" rel="noopener noreferrer">{fmtGPS(exif.gps_lat, exif.gps_lon)}</a>
            </span>
          </div>
        {/if}
        {#if namedPeople.length > 0 || unnamedCount > 0}
          <div class="row">
            <span class="k">{$i18n('photos.people.title')}</span>
            <span class="v people-list">
              {#each namedPeople as f (f.id)}
                <a href="/photos/people/{encodeURIComponent(f.person_id ?? '')}">{f.person_name}</a>
              {/each}
              {#if unnamedCount > 0}
                <span class="unnamed">{$i18n.n('photos.viewer.unnamedCount', unnamedCount)}</span>
              {/if}
            </span>
          </div>
        {/if}
        {#if !exif}
          <div class="row muted">{$i18n('photos.viewer.noExif')}</div>
        {/if}
      </aside>
    {/if}
  {:else}
    <div class="state">{$i18n('photos.viewer.notAvailable')}</div>
  {/if}
</div>

<AlbumPicker
  open={albumPickerOpen}
  mediaItemIds={item ? [item.id] : []}
  onclose={() => albumPickerOpen = false}
/>

{#if item}
  <MetadataEditor
    itemId={item.id}
    initialTitle={item.title}
    initialSummary={item.summary}
    initialTakenAt={item.taken_at}
    open={editMetadataOpen}
    on:close={() => editMetadataOpen = false}
    on:saved={(e) => {
      if (item) {
        item = { ...item, title: e.detail.title, summary: e.detail.summary ?? undefined, taken_at: e.detail.taken_at ?? undefined };
      }
    }}
  />
{/if}

<style>
  .page {
    position: fixed;
    inset: 0;
    background: #000;
    color: #fff;
    overflow: hidden;
    user-select: none;
  }
  .page.dragging { cursor: grabbing; }
  /* In slideshow mode, fade out chrome but leave it focusable on hover. */
  .page.slideshow-on .bar,
  .page.slideshow-on .nav-btn,
  .page.slideshow-on .counter {
    opacity: 0;
    transition: opacity 0.4s;
    pointer-events: none;
  }
  .page.slideshow-on:hover .bar,
  .page.slideshow-on:hover .nav-btn,
  .page.slideshow-on:hover .counter {
    opacity: 1;
    pointer-events: auto;
  }
  .page.slideshow-on .bar > * { pointer-events: auto; }

  .bar {
    position: absolute;
    top: 0; left: 0; right: 0;
    z-index: 10;
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.6rem 0.9rem;
    background: linear-gradient(to bottom, rgba(0,0,0,0.7), transparent);
    pointer-events: none;
  }
  .bar > * { pointer-events: auto; }
  .bar-spacer { flex: 1; }

  .title-block { display: flex; flex-direction: column; min-width: 0; }
  .title { font-size: 0.9rem; font-weight: 600; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .subtitle { font-size: 0.72rem; color: rgba(255,255,255,0.6); }

  .icon-btn {
    width: 32px; height: 32px;
    background: rgba(255,255,255,0.1);
    border: 1px solid rgba(255,255,255,0.15);
    border-radius: 6px;
    color: #fff;
    font-size: 0.95rem;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    transition: background 0.12s;
  }
  .icon-btn:hover:not(:disabled) { background: rgba(255,255,255,0.2); }
  .icon-btn:disabled { opacity: 0.35; cursor: not-allowed; }
  .icon-btn.on { background: rgba(124,106,247,0.4); border-color: rgba(124,106,247,0.6); }

  .zoom-pct {
    font-size: 0.72rem;
    color: rgba(255,255,255,0.7);
    min-width: 38px;
    text-align: center;
    font-variant-numeric: tabular-nums;
  }

  .frame {
    position: absolute;
    inset: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    overflow: hidden;
    touch-action: none;
  }
  /* The stage is the photo's own box: face boxes are positioned in % of it,
     and zoom / pan transform it as one. */
  .stage {
    position: relative;
    display: block;
    line-height: 0;
    transition: transform 0.18s ease-out;
    will-change: transform;
  }
  .stage img {
    max-width: 100vw;
    max-height: 100vh;
    object-fit: contain;
    display: block;
  }
  .page.dragging .stage { transition: none; }

  /* Face boxes: hidden until the pointer is over the photo (or Faces is
     on). They sit on the photo itself, so they're drawn light-on-dark with
     a dark halo to read on any image, like the viewer's other chrome. */
  .face {
    position: absolute;
    padding: 0;
    background: transparent;
    border: 2px solid rgba(255, 255, 255, 0.85);
    border-radius: 4px;
    box-shadow: 0 0 0 1px rgba(0, 0, 0, 0.45);
    cursor: pointer;
    opacity: 0;
    transition: opacity 0.15s;
    line-height: 1.2;
  }
  .stage:hover .face,
  .stage.faces-on .face,
  .face:focus-visible,
  .face.active { opacity: 1; }
  .face:not(.named) { border-style: dashed; }
  .face.active { border-color: var(--accent); }
  .face-name {
    position: absolute;
    left: 50%;
    top: 100%;
    transform: translate(-50%, 4px);
    white-space: nowrap;
    font-size: 0.72rem;
    padding: 0.15rem 0.45rem;
    border-radius: 4px;
    background: var(--bg-elevated);
    color: var(--text-primary);
    border: 1px solid var(--border-strong);
    opacity: 0;
    pointer-events: none;
    transition: opacity 0.12s;
  }
  .face:hover .face-name,
  .face:focus-visible .face-name,
  .stage.faces-on .face.named .face-name { opacity: 1; }

  .face-editor {
    position: absolute;
    left: 50%;
    bottom: 3.5rem;
    transform: translateX(-50%);
    z-index: 12;
    width: min(360px, calc(100vw - 32px));
    background: var(--bg-elevated);
    color: var(--text-primary);
    border: 1px solid var(--border-strong);
    border-radius: 10px;
    padding: 0.8rem;
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    box-shadow: 0 12px 32px rgba(0, 0, 0, 0.35);
  }
  .face-editor label { font-size: 0.75rem; color: var(--text-secondary); }
  .face-editor input {
    width: 100%;
    box-sizing: border-box;
    padding: 0.45rem 0.6rem;
    border-radius: 6px;
    border: 1px solid var(--border-strong);
    background: var(--input-bg);
    color: var(--text-primary);
    font-size: 0.85rem;
  }
  .face-editor-actions { display: flex; gap: 0.4rem; flex-wrap: wrap; }
  .face-editor-actions button {
    padding: 0.35rem 0.7rem;
    border-radius: 6px;
    font-size: 0.78rem;
    cursor: pointer;
    border: 1px solid var(--border-strong);
  }
  .fe-primary { background: var(--accent); color: #fff; border-color: var(--accent) !important; }
  .fe-secondary { background: transparent; color: var(--text-primary); }
  .face-editor-actions button:hover:not(:disabled) { filter: brightness(1.1); }
  :global([data-theme="light"]) .fe-primary:hover:not(:disabled) { filter: none; background: var(--accent-hover); }
  .face-editor-actions button:disabled { opacity: 0.5; cursor: not-allowed; }

  .people-list { display: flex; flex-wrap: wrap; gap: 0.35rem 0.6rem; }
  .people-list .unnamed { color: rgba(255,255,255,0.45); }
  a.icon-btn { text-decoration: none; }

  .nav-btn {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    width: 44px;
    height: 64px;
    background: rgba(0,0,0,0.5);
    border: none;
    color: #fff;
    font-size: 2rem;
    line-height: 1;
    cursor: pointer;
    border-radius: 6px;
    opacity: 0.4;
    transition: opacity 0.15s, background 0.15s;
    z-index: 5;
  }
  .nav-btn:hover { opacity: 1; background: rgba(0,0,0,0.75); }
  .nav-btn.left { left: 0.6rem; }
  .nav-btn.right { right: 0.6rem; }

  .counter {
    position: absolute;
    bottom: 1rem;
    left: 50%;
    transform: translateX(-50%);
    background: rgba(0,0,0,0.55);
    padding: 0.3rem 0.7rem;
    border-radius: 999px;
    font-size: 0.72rem;
    color: rgba(255,255,255,0.8);
    font-variant-numeric: tabular-nums;
  }

  .info {
    position: absolute;
    top: 0;
    right: 0;
    bottom: 0;
    width: 320px;
    max-width: 88vw;
    background: rgba(20,20,22,0.95);
    backdrop-filter: blur(12px);
    border-left: 1px solid rgba(255,255,255,0.1);
    padding: 4rem 1.25rem 1.5rem;
    overflow-y: auto;
    z-index: 8;
  }
  .info h3 {
    font-size: 0.95rem;
    font-weight: 600;
    margin-bottom: 1rem;
    word-break: break-word;
  }
  .row {
    display: flex;
    flex-direction: column;
    gap: 0.15rem;
    margin-bottom: 0.85rem;
    font-size: 0.78rem;
  }
  .row .k {
    color: rgba(255,255,255,0.45);
    font-size: 0.68rem;
    text-transform: uppercase;
    letter-spacing: 0.06em;
  }
  .row .v { color: rgba(255,255,255,0.92); }
  .row.muted { color: rgba(255,255,255,0.45); }
  .row a { color: #a78bfa; text-decoration: none; }
  .row a:hover { text-decoration: underline; }

  .state {
    position: absolute;
    inset: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    color: rgba(255,255,255,0.6);
    font-size: 0.9rem;
  }
  .state.error { color: #f87171; }

  @media (max-width: 600px) {
    .info { width: 88vw; }
    .nav-btn { width: 36px; height: 54px; font-size: 1.6rem; }
  }
</style>
