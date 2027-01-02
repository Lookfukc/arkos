// Package metrics 以 Prometheus 的文本格式提供运行指标：请求数、耗时、收发字节、磁盘、集群概况。
// 只用标准库，不引第三方的指标库；每一项的值在抓取的时候现算。
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Registry 是一组指标，按登记的先后输出。零值可用。
type Registry struct {
	mu    sync.Mutex
	items []*collector
}

// collector 是一项指标：名字、种类、说明，和把它现在所有的序列写出来的函数。
type collector struct {
	name, kind, help string
	write            func(w io.Writer)
}

func (r *Registry) add(c *collector) {
	r.mu.Lock()
	r.items = append(r.items, c)
	r.mu.Unlock()
}

// WriteTo 按文本格式写出全部指标。
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	items := append([]*collector(nil), r.items...)
	r.mu.Unlock()
	var b strings.Builder
	for _, c := range items {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", c.name, c.help, c.name, c.kind)
		c.write(&b)
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

// Handler 给出只应答 /metrics 的处理函数。
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/metrics" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = r.WriteTo(w)
	})
}

// Add 登记一项自己写序列的指标：write 按文本格式逐行写出现在的序列（不带 # HELP / # TYPE）。
func (r *Registry) Add(name, kind, help string, write func(w io.Writer)) {
	r.add(&collector{name: name, kind: kind, help: help, write: write})
}

// OptionalGauge 登记一个这一轮可能没有值的数：fn 的第二个返回值是 false 时这一轮不输出它。
func (r *Registry) OptionalGauge(name, help string, fn func() (float64, bool)) {
	r.Add(name, "gauge", help, func(w io.Writer) {
		if v, ok := fn(); ok {
			writeSample(w, name, nil, v)
		}
	})
}

func formatFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// writeSample 写一行「名字{标签=值,…} 数」。
func writeSample(w io.Writer, name string, labels []label, value float64) {
	w.Write([]byte(name))
	if len(labels) > 0 {
		w.Write([]byte{'{'})
		for i, l := range labels {
			if i > 0 {
				w.Write([]byte{','})
			}
			w.Write([]byte(l.k))
			w.Write([]byte(`="`))
			w.Write([]byte(escapeLabel(l.v)))
			w.Write([]byte{'"'})
		}
		w.Write([]byte{'}'})
	}
	w.Write([]byte{' '})
	w.Write([]byte(formatFloat(value)))
	w.Write([]byte{'\n'})
}

type label struct{ k, v string }

func escapeLabel(v string) string {
	if !strings.ContainsAny(v, "\\\n\"") {
		return v
	}
	return strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`).Replace(v)
}

// counter 是只增不减的数。
type counter struct{ v atomic.Int64 }

// Add 加上 n。
func (c *counter) Add(n int64) { c.v.Add(n) }

func (r *Registry) one(name, help, kind string, value func() float64) {
	r.add(&collector{name: name, kind: kind, help: help, write: func(w io.Writer) {
		writeSample(w, name, nil, value())
	}})
}

// Counter 登记一个只增不减的数。
func (r *Registry) Counter(name, help string) *counter {
	c := &counter{}
	r.one(name, help, "counter", func() float64 { return float64(c.v.Load()) })
	return c
}

// Gauge 登记一个上下浮动的数：每次抓取时调用 fn 取值。
func (r *Registry) Gauge(name, help string, fn func() float64) {
	r.one(name, help, "gauge", fn)
}

// Labeled 是按几个标签分开数的计数（例如按接口、操作名和状态码）。
type Labeled struct {
	name   string
	names  []string
	mu     sync.Mutex
	values map[string][]label
	counts map[string]*counter
}

// LabeledCounter 登记一个带标签的计数：labels 是标签名，取值时给的个数要和它一样多。
func (r *Registry) LabeledCounter(name, help string, labels ...string) *Labeled {
	l := &Labeled{name: name, names: labels, values: map[string][]label{}, counts: map[string]*counter{}}
	r.add(&collector{name: name, kind: "counter", help: help, write: l.write})
	return l
}

// With 给出这些标签值对应的那一个计数；个数对不上时给一个不输出的一次性计数。
func (l *Labeled) With(values ...string) *counter {
	if len(values) != len(l.names) {
		return &counter{}
	}
	key := strings.Join(values, "\x00")
	l.mu.Lock()
	defer l.mu.Unlock()
	c, ok := l.counts[key]
	if !ok {
		labels := make([]label, len(values))
		for i, v := range values {
			labels[i] = label{l.names[i], v}
		}
		c = &counter{}
		l.values[key], l.counts[key] = labels, c
	}
	return c
}

func (l *Labeled) write(w io.Writer) {
	l.mu.Lock()
	keys := make([]string, 0, len(l.counts))
	for k := range l.counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type row struct {
		labels []label
		value  float64
	}
	rows := make([]row, 0, len(keys))
	for _, k := range keys {
		rows = append(rows, row{l.values[k], float64(l.counts[k].v.Load())})
	}
	l.mu.Unlock()
	for _, x := range rows {
		writeSample(w, l.name, x.labels, x.value)
	}
}

var histogramBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// histogram 是耗时分布：各段各有多少次，总共多少次、加起来多少秒。
type histogram struct {
	counts []atomic.Int64 // 每段一个；最后一段是「超过最大的界限」
	n      atomic.Int64
	sumNs  atomic.Int64
}

// Observe 记下一次耗时。
func (h *histogram) Observe(d time.Duration) {
	sec := d.Seconds()
	slot := len(histogramBuckets)
	for i, edge := range histogramBuckets {
		if sec <= edge {
			slot = i
			break
		}
	}
	h.counts[slot].Add(1)
	h.n.Add(1)
	h.sumNs.Add(int64(d))
}

// Histogram 登记一个耗时分布（单位秒）。
func (r *Registry) Histogram(name, help string) *histogram {
	h := &histogram{counts: make([]atomic.Int64, len(histogramBuckets)+1)}
	r.add(&collector{name: name, kind: "histogram", help: help, write: func(w io.Writer) {
		var below int64
		for i, edge := range histogramBuckets {
			below += h.counts[i].Load()
			writeSample(w, name+"_bucket", []label{{"le", formatFloat(edge)}}, float64(below))
		}
		writeSample(w, name+"_bucket", []label{{"le", "+Inf"}}, float64(h.n.Load()))
		writeSample(w, name+"_sum", nil, float64(h.sumNs.Load())/1e9)
		writeSample(w, name+"_count", nil, float64(h.n.Load()))
	}})
	return h
}
