/**
 * RemovalDataNotice — what an uninstall does to the Application's data, in one
 * wording for the Settings tab and the uninstall dialog.
 *
 * The general sentences hold for every Application. The warning names the
 * bound managed databases and shows only when the page knows of one.
 */
import { managedDatabaseAliases } from '@/lib/managedDatabases'

export interface RemovalDataNoticeProps {
  /** The Application's spec.parameters; undefined while not known. */
  parameters?: Record<string, unknown>
  /** Prefix of the test ids. */
  testId: string
}

export function RemovalDataNotice({ parameters, testId }: RemovalDataNoticeProps) {
  const databases = managedDatabaseAliases(parameters)
  return (
    <>
      {databases.length > 0 ? (
        <p className="mb-3 text-xs text-[var(--color-text)]" data-testid={`${testId}-managed-databases`}>
          <strong>Warning:</strong> uninstalling deletes{' '}
          {databases.length === 1 ? 'this managed database' : 'these managed databases'} at once, with all data:{' '}
          <code className="font-mono">{databases.join(', ')}</code>.
        </p>
      ) : null}
      <p className="mb-3 text-xs text-[var(--color-text-dim)]" data-testid={`${testId}-data`}>
        A managed database bound to the Application is deleted at once with its data, and its server with the
        last database on it. The key of a managed bucket ends with the Application; the bucket and what it holds stay until
        it is emptied. Volumes and databases that belong to the Application&apos;s own release can be deleted
        with it. A database or bucket bound from the in-cluster service is kept. Export the data you need
        before you uninstall.
      </p>
    </>
  )
}
