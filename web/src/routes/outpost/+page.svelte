<script lang="ts">
  import OutpostShelf from '#lib/components/OutpostShelf.svelte';
  import { i18n } from '#lib/i18n/index.svelte.ts';
</script>

<svelte:head><title>{$i18n('outpost.title')} — OnScreen</title></svelte:head>
<OutpostShelf />
