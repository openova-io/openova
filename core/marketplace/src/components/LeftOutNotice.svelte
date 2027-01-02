<script lang="ts">
  // Names the applications that were taken out of the order and why. The
  // paragraph stands empty from the start: a screen reader announces a change
  // inside a region it knows, not surely one that arrives with its text.
  import { leftOutSentence, type CartState } from '../lib/cart';

  let { cart }: { cart: CartState } = $props();
  const sentence = $derived(leftOutSentence(cart));
</script>

<p class={[sentence && 'mb-4 rounded-lg border border-[var(--color-border)] p-3 text-sm text-[var(--color-text)]']} role="status" data-testid="cart-left-out">{sentence}</p>
