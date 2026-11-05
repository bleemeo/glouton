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

// A service's own metrics (redis_memory, nginx_requests…) carry its
// instance in the item label, or no item for a service running on the
// host, which the empty matcher selects.
export function serviceMetricSelector(s: Service): string {
  return `{item="${escapeLabelValue(s.instance)}"}`;
}
