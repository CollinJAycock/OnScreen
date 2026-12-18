<script lang="ts">
  // Return on the app's first screen (lib/appExit): Exit / Cancel, the
  // exit confirmation Samsung's Return Key Policy asks the app to build as
  // an HTML element. The options dialog's own handling: the
  // D-pad stays in it, the pointer hovers and clicks its buttons, and Back
  // cancels (its back-stack entry). Modal (focusModal): nothing behind it
  // takes the ring while it's up. Starts on Cancel, so a second stray Return
  // or OK doesn't end the app; Return, then ↑ and OK, does.
  import OptionsDialog from './OptionsDialog.svelte';
  import { focusModal } from '#lib/focus/focusable.ts';
  import { i18n } from '#lib/i18n/index.svelte.ts';

  interface Props {
    onexit: () => void;
    oncancel: () => void;
  }
  let { onexit, oncancel }: Props = $props();
</script>

<div class="exit-popup" use:focusModal>
  <OptionsDialog
    title={$i18n('exit.title')}
    options={[{ label: $i18n('exit.exit'), onselect: () => onexit() }]}
    oncancel={() => oncancel()}
    focusCancel
  />
</div>
