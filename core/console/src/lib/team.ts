/**
 * An application of the Organization signs people in with the Organization's own realm, and that realm holds
 * the people of the Organization's owners list (docs/adr/0069). An invitation and a removal on this page
 * change that list.
 */
export const SIGN_IN_NOTE =
  'A person you invite signs in to this console and to the applications of the Organization with the invited ' +
  'e-mail address. Removing the person here takes both away.';
