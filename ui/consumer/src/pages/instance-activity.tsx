/** Instance Activity tab: when the instance started, stopped, or failed. */
import { ResourceActivityExplorer } from '../components/resource-activity';
import { computeActivityLinkResolver, instanceActivityResource } from '../lib/activity';
import { useInstanceOutlet } from './instance-outlet-context';
import { useMemo } from 'react';

export default function InstanceActivity() {
  const { instance, workloadName, workloadHref, projectId } = useInstanceOutlet();
  const owner = workloadName ?? instance.workloadName ?? '';
  const resolveLink = useMemo(
    () => computeActivityLinkResolver(owner, workloadHref),
    [owner, workloadHref]
  );
  return (
    <ResourceActivityExplorer
      projectId={projectId}
      resource={instanceActivityResource(instance.name)}
      resolveLink={resolveLink}
    />
  );
}
