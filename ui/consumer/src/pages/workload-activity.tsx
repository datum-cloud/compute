/**
 * Workload Activity tab: the workload's own changes (who created or updated
 * it) and what happened to its instances in each region.
 */
import { ResourceActivityExplorer } from '../components/resource-activity';
import { computeActivityLinkResolver, workloadActivityResource } from '../lib/activity';
import { useWorkloadOutlet } from './workload-outlet-context';
import { useMemo } from 'react';

export default function WorkloadActivity() {
  const { workload, projectId, overviewHref } = useWorkloadOutlet();
  const resolveLink = useMemo(
    () => computeActivityLinkResolver(workload.name, overviewHref),
    [workload.name, overviewHref]
  );
  return (
    <ResourceActivityExplorer
      projectId={projectId}
      resource={workloadActivityResource(workload)}
      resolveLink={resolveLink}
    />
  );
}
