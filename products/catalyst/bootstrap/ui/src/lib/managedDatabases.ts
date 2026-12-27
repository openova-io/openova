/**
 * The managed databases an Application holds through the capability binding.
 *
 * The install route records a binding under
 * `spec.parameters.bindings.<alias>` with its `capability` and the
 * `implementation` that serves it. bp-postgres-managed drops the database with
 * its data when the Application is removed; bp-postgres keeps it
 * (databaseReclaimPolicy: retain). So the implementation decides, not the
 * capability alone.
 */
const MANAGED_DATABASE = 'bp-postgres-managed'

/** The aliases of the bound managed databases, sorted; empty when none is bound or the parameters are not known. */
export function managedDatabaseAliases(parameters: Record<string, unknown> | undefined): string[] {
  const bindings = parameters?.bindings
  if (!bindings || typeof bindings !== 'object') return []
  return Object.entries(bindings as Record<string, { implementation?: unknown } | null>)
    .filter(([, binding]) => binding?.implementation === MANAGED_DATABASE)
    .map(([alias]) => alias)
    .sort()
}
