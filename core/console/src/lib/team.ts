/**
 * An application of the Organization signs people in with the Organization's own realm, and that realm holds
 * the people of the Organization's owners list only (docs/adr/0069). An invitation on the Team page changes the
 * members of the console and not that list, so the page says it before a colleague is sent to a door that stays closed.
 */
export const SIGN_IN_NOTE =
  'This list is for the console. An invitation here does not yet give a sign-in to the applications of the ' +
  'Organization: they open for the people the Organization was created with. Ask your provider to add a colleague there.';
