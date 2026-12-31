/**
 * What a customer reads on the Applications page while the sign-in of the
 * Organization is not ready. An application that signs its users in answers
 * "closed" until then although its workload runs, so neither INSTALLED nor NOT
 * SERVING on its card says why.
 *
 * '' = nothing to say: the sign-in is ready, or its state could not be read.
 */
export function signInNote(signIn: string): string {
  switch (signIn) {
    case 'pending':
      return 'The sign-in of your organization is still being set up. An application that needs it stays closed until it is ready.';
    case 'failed':
      return 'The sign-in of your organization could not be set up yet. An application that needs it stays closed; the platform keeps trying. If this stays, ask your provider, who can read the reason.';
    case 'off':
      return 'Your organization has no sign-in of its own here. An application that needs it stays closed.';
    default:
      return '';
  }
}
