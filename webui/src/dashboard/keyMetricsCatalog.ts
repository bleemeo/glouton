// Per-service-type lookup of the 2-3 metrics worth showing in the
// service drawer. Each name must be one Glouton emits for that service
// by default (agent/metric-filter/metric.go, checked by
// TestKeyMetricsCatalogNames) and have a single series per service
// instance, unless `sum` is set. If a metric is not present for a given
// install, the corresponding card silently doesn't render.

export type ServiceKeyMetric = {
  // PromQL metric name (without the service filter, which is added at
  // query time).
  metric: string;
  // User-facing label.
  label: string;
  // How to format the value. "rate" is for metrics Glouton already
  // stores per second: it only adds the "/s" unit.
  format: "percent" | "bytes" | "count" | "rate";
  // The metric has one series per sub-item of the service (e.g. per
  // haproxy proxy): the card shows their sum.
  sum?: boolean;
  // Optional Y-axis cap for the sparkline (only useful for bounded
  // metrics like memory used %).
  yMax?: number;
  // Sparkline accent colour.
  color: string;
};

const ACCENT_BLUE = "#4F8DF5";
const ACCENT_VIOLET = "#8B5CF6";
const ACCENT_GREEN = "#10B981";

export const SERVICE_KEY_METRICS: Record<string, ServiceKeyMetric[]> = {
  redis: [
    {
      metric: "redis_memory",
      label: "Memory used",
      format: "bytes",
      color: ACCENT_BLUE,
    },
    {
      metric: "redis_current_connections_clients",
      label: "Connected clients",
      format: "count",
      color: ACCENT_VIOLET,
    },
    {
      metric: "redis_total_operations",
      label: "Ops/s",
      format: "rate",
      color: ACCENT_GREEN,
    },
  ],
  postgresql: [
    // postgresql_commit and postgresql_rollback only exist per database,
    // for the databases listed in the service's detailed_items.
    {
      metric: "postgresql_commit_sum",
      label: "Commits/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
    {
      metric: "postgresql_rollback_sum",
      label: "Rollbacks/s",
      format: "rate",
      color: "#EF4444",
    },
  ],
  mysql: [
    {
      metric: "mysql_threads_running",
      label: "Active threads",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "mysql_queries",
      label: "Queries/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
    {
      metric: "mysql_slow_queries",
      label: "Slow queries/s",
      format: "rate",
      color: "#F59E0B",
    },
  ],
  nginx: [
    {
      metric: "nginx_requests",
      label: "Requests/s",
      format: "rate",
      color: ACCENT_BLUE,
    },
    {
      metric: "nginx_connections_active",
      label: "Active connections",
      format: "count",
      color: ACCENT_VIOLET,
    },
  ],
  apache: [
    {
      metric: "apache_requests",
      label: "Requests/s",
      format: "rate",
      color: ACCENT_BLUE,
    },
    {
      metric: "apache_busy_workers",
      label: "Busy workers",
      format: "count",
      color: ACCENT_VIOLET,
    },
  ],
  mongodb: [
    {
      metric: "mongodb_open_connections",
      label: "Connections",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "mongodb_queries",
      label: "Queries/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
  ],
  rabbitmq: [
    {
      metric: "rabbitmq_messages_count",
      label: "Queued messages",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "rabbitmq_consumers",
      label: "Consumers",
      format: "count",
      color: ACCENT_VIOLET,
    },
    {
      metric: "rabbitmq_messages_unacked_count",
      label: "Unacked",
      format: "count",
      color: "#F59E0B",
    },
  ],
  elasticsearch: [
    {
      metric: "elasticsearch_search",
      label: "Queries/s",
      format: "rate",
      color: ACCENT_BLUE,
    },
    {
      metric: "elasticsearch_docs_count",
      label: "Documents",
      format: "count",
      color: ACCENT_VIOLET,
    },
  ],
  cassandra: [
    {
      metric: "cassandra_jvm_heap_used",
      label: "JVM heap",
      format: "bytes",
      color: ACCENT_BLUE,
    },
    {
      // cassandra_read_requests is per table.
      metric: "cassandra_read_requests_sum",
      label: "Reads/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
  ],
  haproxy: [
    // Split per proxy. Only backends report act and qcur, so their sum
    // doesn't count frontends a second time.
    {
      metric: "haproxy_act",
      label: "Active servers",
      format: "count",
      sum: true,
      color: ACCENT_GREEN,
    },
    {
      metric: "haproxy_qcur",
      label: "Queued requests",
      format: "count",
      sum: true,
      color: "#F59E0B",
    },
  ],
  memcached: [
    {
      metric: "memcached_connections_current",
      label: "Connections",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "memcached_ops_get_hits",
      label: "Cache hits/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
  ],
  nats: [
    {
      metric: "nats_connections",
      label: "Connections",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "nats_in_msgs",
      label: "Incoming msg/s",
      format: "rate",
      color: ACCENT_VIOLET,
    },
  ],
  zookeeper: [
    {
      metric: "zookeeper_connections",
      label: "Connections",
      format: "count",
      color: ACCENT_BLUE,
    },
    {
      metric: "zookeeper_znode_count",
      label: "Znodes",
      format: "count",
      color: ACCENT_VIOLET,
    },
  ],
};

export function keyMetricsFor(serviceName: string): ServiceKeyMetric[] {
  return SERVICE_KEY_METRICS[serviceName.toLowerCase()] ?? [];
}
