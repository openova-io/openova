<script lang="ts">
  // The Environments in which a member installs, upgrades and removes
  // applications (ACC-671), to tick. Only Environments that exist are offered.
  let { legend, names, chosen = $bindable() }: { legend: string; names: string[]; chosen: string[] } = $props();
</script>

<fieldset class="min-w-0">
  <legend class="mb-1 text-sm text-[var(--color-text-dim)]">{legend}</legend>
  <div class="flex flex-wrap gap-x-4 gap-y-1">
    {#each names as name (name)}
      <label class="flex items-center gap-2 text-sm text-[var(--color-text)]">
        <input type="checkbox" value={name} bind:group={chosen} />
        {name}
      </label>
    {/each}
  </div>
</fieldset>
