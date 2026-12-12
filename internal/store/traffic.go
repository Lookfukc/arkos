package store

import (
	"context"
	"database/sql"
	"time"
)

const trafficHourLayout = "2006-01-02T15"

// RecordTraffic 将一次 S3 请求的入站/出站字节数与请求数累加到对应小时桶。
func (m *sqliteMeta) RecordTraffic(ctx context.Context, at time.Time, ingressBytes, egressBytes, requests int64) error {
	if ingressBytes < 0 {
		ingressBytes = 0
	}
	if egressBytes < 0 {
		egressBytes = 0
	}
	hour := at.UTC().Format(trafficHourLayout)
	return m.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
INSERT INTO traffic_stats (bucket_hour, ingress_bytes, egress_bytes, requests)
VALUES (?, ?, ?, ?)
ON CONFLICT(bucket_hour) DO UPDATE SET
  ingress_bytes = ingress_bytes + excluded.ingress_bytes,
  egress_bytes  = egress_bytes  + excluded.egress_bytes,
  requests      = requests      + excluded.requests`,
			hour, ingressBytes, egressBytes, requests,
		)
		return err
	})
}

// QueryTraffic 查询自 since 起的全部小时桶统计（按时间升序）。
func (m *sqliteMeta) QueryTraffic(ctx context.Context, since time.Time) ([]TrafficBucket, error) {
	sinceKey := since.UTC().Format(trafficHourLayout)
	rows, err := m.db.QueryContext(ctx,
		`SELECT bucket_hour, ingress_bytes, egress_bytes, requests FROM traffic_stats WHERE bucket_hour >= ? ORDER BY bucket_hour ASC`,
		sinceKey,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrafficBucket
	for rows.Next() {
		var b TrafficBucket
		if err := rows.Scan(&b.Hour, &b.IngressBytes, &b.EgressBytes, &b.Requests); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
