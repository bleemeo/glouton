// PromQL selectors scoped to a single service instance. Two services
// of the same type (e.g. two redis containers) share their metric
// names, so a bare metric name would mix them up.

import type { Service } from "../api/types";
import { escapeLabelValue } from "../monitors/promql";

// service_status carries the service name and instance as labels
// (discovery.Service.LabelsOfStatus). A service running on the host
// has no service_instance label, which the empty matcher selects.
export function serviceStatusSelector(s: Service): string {
  return `{service="${escapeLabelValue(s.name)}",service_instance="${escapeLabelValue(s.instance)}"}`;
}

function escapeRegex(v: string): string {
  return v.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

// A service's own metrics (redis_memory, nginx_requests…) don't carry
// the service as labels: /data/services lists the item label values
// they use, found through their annotations. null when the service
// has no metric yet.
export function serviceMetricSelector(s: Service): string | null {
  const items = s.metricItems ?? [];

  if (items.length === 0) return null;

  if (items.length === 1) return `{item="${escapeLabelValue(items[0])}"}`;

  return `{item=~"${escapeLabelValue(items.map(escapeRegex).join("|"))}"}`;
}
