package metrics

import (
	"context"
	"io"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Lookfukc/arkos/internal/store"
)

// HTTP 记数据口和管理口的请求：个数（按操作和状态码）、耗时、收发的字节数。
type HTTP struct {
	requests *Labeled
	ports    map[string]*portMeter
}

type portMeter struct {
	duration *histogram
	in, out  *counter
}

// NewHTTP 登记数据口（s3）和管理口（admin）的请求指标。
func NewHTTP(reg *Registry) *HTTP {
	requests := reg.LabeledCounter("arkos_http_requests_total", "Requests handled, by port, operation and status code.", "port", "op", "code")
	ports := map[string]*portMeter{}
	for _, port := range []string{"s3", "admin"} {
		ports[port] = &portMeter{
			duration: reg.Histogram("arkos_"+port+"_request_duration_seconds", "Handling time of requests on the "+port+" port in seconds."),
			in:       reg.Counter("arkos_"+port+"_request_bytes_total", "Request body bytes received on the "+port+" port."),
			out:      reg.Counter("arkos_"+port+"_response_bytes_total", "Response body bytes sent on the "+port+" port."),
		}
	}
	return &HTTP{requests: requests, ports: ports}
}

// Observe 记一次处理完的请求。op 是操作名（管理口固定是 api 或 console），status 是状态码，in / out 是收发的字节数。
func (h *HTTP) Observe(port, op string, status int, d time.Duration, in, out int64) {
	m, ok := h.ports[port]
	if !ok {
		return
	}
	h.requests.With(port, op, strconv.Itoa(status)).Add(1)
	m.duration.Observe(d)
	m.in.Add(in)
	m.out.Add(out)
}

// clusterCache 是集群概况的缓存：算一遍要读根分区，抓取很密时不每次都算。
type clusterCache struct {
	mu   sync.Mutex
	at   time.Time
	last store.ClusterHealth
}

func (c *clusterCache) get(ctx context.Context, e *store.Engine) (store.ClusterHealth, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < 5*time.Second {
		return c.last, nil
	}
	h, err := e.Meta.ClusterHealth(ctx)
	if err != nil {
		return c.last, err
	}
	c.last, c.at = h, time.Now()
	return h, nil
}

func bit(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// RegisterEngine 登记节点和集群的概况：版本、运行时长、磁盘、入群情况、分区和卷的健康度、Go 运行时读数。
// 集群概况每次抓取现算（5 秒内重复抓取用上一次的数）；读不到的那一轮不输出这几项。
func RegisterEngine(reg *Registry, e *store.Engine, version string) {
	reg.Add("arkos_build_info", "gauge", "Version of the running node.", func(w io.Writer) {
		writeSample(w, "arkos_build_info", []label{{"version", version}}, 1)
	})
	reg.Gauge("arkos_uptime_seconds", "Seconds since the node started.", func() float64 { return e.Uptime().Seconds() })
	reg.Gauge("arkos_node_disk_capacity_bytes", "Capacity of the disk holding the data directory.", func() float64 {
		total, _, _ := e.DiskSpace()
		return float64(total)
	})
	reg.Gauge("arkos_node_disk_free_bytes", "Free space on the disk holding the data directory.", func() float64 {
		_, free, _ := e.DiskSpace()
		return float64(free)
	})
	reg.Gauge("arkos_node_disk_low", "1 while new writes are refused because the disk is nearly full.", func() float64 {
		_, _, low := e.DiskSpace()
		return bit(low)
	})
	reg.Gauge("arkos_cluster_ready", "1 while this node is caught up with the root partition and can take requests.", func() float64 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return bit(e.Ready(ctx))
	})

	cache := &clusterCache{}
	health := func(name, help string, get func(h store.ClusterHealth) float64) {
		reg.OptionalGauge(name, help, func() (float64, bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			h, err := cache.get(ctx, e)
			if err != nil {
				return 0, false
			}
			return get(h), true
		})
	}
	health("arkos_cluster_nodes", "Nodes in the cluster.", func(h store.ClusterHealth) float64 { return float64(h.Total) })
	health("arkos_cluster_nodes_online", "Nodes that are online.", func(h store.ClusterHealth) float64 { return float64(h.Online) })
	health("arkos_cluster_shards", "Object shards.", func(h store.ClusterHealth) float64 { return float64(h.Shards) })
	health("arkos_cluster_shards_under_replicated", "Object shards with fewer copies than configured.", func(h store.ClusterHealth) float64 { return float64(h.UnderReplicated) })
	health("arkos_cluster_shards_unavailable", "Object shards with no copy online.", func(h store.ClusterHealth) float64 { return float64(h.Unavailable) })
	health("arkos_cluster_volumes", "Volumes in the cluster.", func(h store.ClusterHealth) float64 { return float64(h.Volumes) })
	health("arkos_cluster_volumes_under_replicated", "Volumes with fewer copies than configured.", func(h store.ClusterHealth) float64 { return float64(h.VolumesUnderReplicated) })
	health("arkos_cluster_volumes_unavailable", "Volumes with no copy online.", func(h store.ClusterHealth) float64 { return float64(h.VolumesUnavailable) })
	health("arkos_cluster_volumes_behind", "Volume copies that are shorter than their primary.", func(h store.ClusterHealth) float64 { return float64(h.VolumesBehind) })

	reg.Gauge("go_goroutines", "Number of goroutines.", func() float64 { return float64(runtime.NumGoroutine()) })
	reg.Gauge("go_memstats_alloc_bytes", "Bytes of heap objects allocated by the process.", func() float64 { return float64(heapStat().Alloc) })
	reg.Gauge("go_memstats_sys_bytes", "Bytes of memory obtained from the operating system.", func() float64 { return float64(heapStat().Sys) })
	reg.Gauge("go_gc_runs_total", "Garbage collections completed.", func() float64 { return float64(heapStat().NumGC) })
}

func heapStat() runtime.MemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}
