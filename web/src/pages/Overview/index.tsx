import { Button, Card, Col, Empty, Progress, Row, Segmented, Space, Table, Tag, Tooltip } from "antd";
import {
  ApiOutlined,
  CloudServerOutlined,
  DatabaseOutlined,
  KeyOutlined,
  ReloadOutlined,
  SwapOutlined,
} from "@ant-design/icons";
import type { EChartsOption } from "echarts";
import { useCallback, useEffect, useMemo, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import bucketService from "@/api/service/bucketService";
import overviewService from "@/api/service/overviewService";
import EChart from "@/components/EChart";
import { useI18n } from "@/contexts/I18nContext";
import { useThemeContext } from "@/contexts/ThemeContext";
import { useAuthStore } from "@/stores";
import type { Bucket, Overview as OverviewData } from "@/types";
import { formatSize } from "@/utils/formatSize";
import { isSuperAdmin } from "@/utils/perm";
import { formatTime, formatUptime } from "@/utils/time";
import "../console.scss";

const PIE_COLORS = ["#2563eb", "#0ea5e9", "#10b981", "#f59e0b", "#6366f1", "#64748b"];

const Overview: React.FC = () => {
  const navigate = useNavigate();
  const { isDark } = useThemeContext();
  const { t } = useI18n();
  const me = useAuthStore((s) => s.user);
  const superUser = isSuperAdmin(me);
  const [range, setRange] = useState<"24h" | "7d">("24h");
  const [data, setData] = useState<OverviewData | null>(null);
  const [buckets, setBuckets] = useState<Bucket[]>([]);
  const [loading, setLoading] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [overview, list] = await Promise.all([overviewService.get(range), bucketService.list()]);
      if (overview?.code === 200 && overview.data) setData(overview.data);
      if (list?.code === 200 && Array.isArray(list.data)) setBuckets(list.data);
    } finally {
      setLoading(false);
    }
  }, [range]);

  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 15000);
    return () => window.clearInterval(timer);
  }, [load]);

  const usedPercent =
    data && data.capacityBytes > 0
      ? Math.min(100, Math.round((data.usedBytes / data.capacityBytes) * 1000) / 10)
      : 0;

  const axisColor = isDark ? "#a1a1aa" : "#667085";
  const splitLineColor = isDark ? "#222328" : "#f0f2f5";
  const tooltipBg = isDark ? "#18191e" : "#ffffff";
  const tooltipBorder = isDark ? "#27272a" : "#e4e7ec";
  const tooltipText = isDark ? "#f4f4f5" : "#101828";

  const trafficOption = useMemo<EChartsOption>(() => {
    const series = data?.trafficSeries ?? [];
    const labels = series.map((p) => p.label);
    const ingress = series.map((p) => p.ingressBytes);
    const egress = series.map((p) => p.egressBytes);
    const hasTraffic = [...ingress, ...egress].some((v) => (v ?? 0) > 0);
    return {
      tooltip: {
        trigger: "axis",
        backgroundColor: tooltipBg,
        borderColor: tooltipBorder,
        textStyle: { color: tooltipText, fontSize: 12 },
        formatter: (params: unknown) => {
          const list = Array.isArray(params) ? params : [];
          if (!list.length) return "";
          const title = (list[0] as { axisValueLabel?: string }).axisValueLabel ?? "";
          const lines = list.map((item: { marker?: string; seriesName?: string; value?: number }) =>
            `${item.marker ?? ""}${item.seriesName}: <b>${formatSize(Number(item.value ?? 0))}</b>`,
          );
          return `<div style="margin-bottom:4px;font-weight:500">${title}</div>${lines.join("<br/>")}`;
        },
      },
      legend: {
        top: 0,
        right: 0,
        textStyle: { color: axisColor, fontSize: 12 },
        itemWidth: 12,
        itemHeight: 8,
      },
      grid: { top: 32, left: 12, right: 12, bottom: 8, containLabel: true },
      xAxis: {
        type: "category",
        boundaryGap: false,
        data: labels,
        axisLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11 },
      },
      yAxis: {
        type: "value",
        splitLine: { lineStyle: { color: splitLineColor } },
        // 一点流量都没有时纵轴只剩 0 到 1 字节，刻度全是 0B，不如不标
        axisLabel: { show: hasTraffic, color: axisColor, fontSize: 11, formatter: (v: number) => formatSize(v) },
      },
      series: [
        {
          name: t("overview.uploadTraffic"),
          type: "line",
          smooth: true,
          showSymbol: false,
          data: ingress,
          itemStyle: { color: "#2563eb" },
          lineStyle: { width: 2, color: "#2563eb" },
          areaStyle: { color: "rgba(37, 99, 235, 0.10)" },
        },
        {
          name: t("overview.downloadTraffic"),
          type: "line",
          smooth: true,
          showSymbol: false,
          data: egress,
          itemStyle: { color: "#10b981" },
          lineStyle: { width: 2, color: "#10b981" },
          areaStyle: { color: "rgba(16, 185, 129, 0.10)" },
        },
      ],
    };
  }, [data, axisColor, splitLineColor, tooltipBg, tooltipBorder, tooltipText, t]);

  const requestOption = useMemo<EChartsOption>(() => {
    const series = data?.trafficSeries ?? [];
    return {
      tooltip: {
        trigger: "axis",
        backgroundColor: tooltipBg,
        borderColor: tooltipBorder,
        textStyle: { color: tooltipText, fontSize: 12 },
      },
      grid: { top: 24, left: 12, right: 12, bottom: 8, containLabel: true },
      xAxis: {
        type: "category",
        data: series.map((p) => p.label),
        axisLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11 },
      },
      yAxis: {
        type: "value",
        minInterval: 1,
        splitLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11 },
      },
      series: [
        {
          name: t("overview.requests"),
          type: "bar",
          barMaxWidth: 20,
          data: series.map((p) => p.requests),
          itemStyle: { color: "#3b82f6", borderRadius: [3, 3, 0, 0] },
        },
      ],
    };
  }, [data, axisColor, splitLineColor, tooltipBg, tooltipBorder, tooltipText, t]);

  const distOption = useMemo<EChartsOption>(() => {
    const items = (data?.bucketDist ?? []).filter((b) => b.size > 0);
    return {
      color: PIE_COLORS,
      tooltip: {
        trigger: "item",
        backgroundColor: tooltipBg,
        borderColor: tooltipBorder,
        textStyle: { color: tooltipText, fontSize: 12 },
        formatter: (p: unknown) => {
          const item = p as { name?: string; value?: number; percent?: number };
          // 只看得到某个桶里一部分路径的人，这一块只算了他看得到的那部分，提示里说明一下
          const partialNote = data?.bucketDist.some((b) => b.name === item.name && b.partial)
            ? ` · ${t("只统计你有权限查看的部分")}`
            : "";
          return `${item.name}: <b>${formatSize(Number(item.value ?? 0))}</b> (${item.percent ?? 0}%)${partialNote}`;
        },
      },
      legend: {
        orient: "vertical",
        right: 8,
        top: "middle",
        textStyle: { color: axisColor, fontSize: 12 },
      },
      series: [
        {
          type: "pie",
          radius: ["52%", "76%"],
          center: ["34%", "50%"],
          avoidLabelOverlap: true,
          label: { show: false },
          data: items.map((b) => ({ name: b.name, value: b.size })),
        },
      ],
    };
  }, [data, axisColor, tooltipBg, tooltipBorder, tooltipText, t]);

  const hasDistData = (data?.bucketDist ?? []).some((b) => b.size > 0);

  const tiles: { label: string; value: string; sub?: string; to?: string; icon: React.ReactNode }[] = [
    {
      label: superUser ? t("overview.buckets") : t("overview.accessibleBuckets"),
      value: String(data?.bucketCount ?? "—"),
      to: "/buckets",
      icon: <DatabaseOutlined />,
    },
    {
      label: t("overview.objects"),
      value: data ? data.objectCount.toLocaleString() : "—",
      icon: <CloudServerOutlined />,
    },
    {
      label: t("overview.usedSpace"),
      value: data ? formatSize(data.usedBytes) : "—",
      sub: data && data.capacityBytes > 0 ? `${formatSize(data.capacityBytes)} · ${usedPercent}%` : undefined,
      icon: <CloudServerOutlined />,
    },
    {
      label: t("overview.todayTraffic"),
      value: data ? formatSize((data.todayIngress ?? 0) + (data.todayEgress ?? 0)) : "—",
      sub: data ? `↑ ${formatSize(data.todayIngress ?? 0)} / ↓ ${formatSize(data.todayEgress ?? 0)}` : undefined,
      icon: <SwapOutlined />,
    },
    {
      label: t("overview.todayRequests"),
      value: data ? (data.todayRequests ?? 0).toLocaleString() : "—",
      icon: <ApiOutlined />,
    },
    {
      label: superUser ? t("overview.accessKeys") : t("overview.myKeys"),
      value: String(data?.accessKeys ?? "—"),
      to: "/keys",
      icon: <KeyOutlined />,
    },
  ];

  return (
    <div>
      <div className="page-head">
        <h2>{t("overview.title")}</h2>
        <Space size={8}>
          <Segmented
            size="small"
            value={range}
            onChange={(v) => setRange(v as "24h" | "7d")}
            options={[
              { label: t("overview.range24h"), value: "24h" },
              { label: t("overview.range7d"), value: "7d" },
            ]}
          />
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}
          </Button>
        </Space>
      </div>

      <div className="kpi-grid">
        {tiles.map((tile) => {
          const body = (
            <>
              <div className="kpi-label">
                {tile.icon} {tile.label}
              </div>
              <div className="kpi-value">{tile.value}</div>
              {tile.sub && <div className="kpi-sub">{tile.sub}</div>}
            </>
          );
          return (
            <div key={tile.label} className="kpi-tile">
              {tile.to ? (
                <Link to={tile.to} className="kpi-link">
                  {body}
                </Link>
              ) : (
                body
              )}
            </div>
          );
        })}
      </div>

      <Row gutter={[14, 14]} style={{ marginBottom: 14 }}>
        <Col xs={24} lg={14}>
          <Card title={t("overview.trafficTrend")} size="small" loading={loading && !data}>
            <EChart option={trafficOption} height={240} />
          </Card>
        </Col>
        <Col xs={24} lg={10}>
          <Card title={t("overview.requestVolume")} size="small" loading={loading && !data}>
            <EChart option={requestOption} height={240} />
          </Card>
        </Col>
      </Row>

      <Row gutter={[14, 14]}>
        <Col xs={24} lg={10}>
          <Card title={t("overview.bucketDist")} size="small" style={{ marginBottom: 14 }} loading={loading && !data}>
            {hasDistData ? (
              <EChart option={distOption} height={190} />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("overview.noObjects")} style={{ margin: "32px 0" }} />
            )}
          </Card>
          <Card title={t("overview.storageAndService")} size="small" loading={loading && !data}>
            {data && data.capacityBytes > 0 && (
              <Progress
                percent={usedPercent}
                showInfo={false}
                status={usedPercent >= 90 ? "exception" : "normal"}
                style={{ marginBottom: 12 }}
              />
            )}
            <div className="kv-list">
              <span className="kv-label">{t("overview.usedFree")}</span>
              <span className="kv-value">
                {data ? `${formatSize(data.usedBytes)} / ${data.freeBytes > 0 ? formatSize(data.freeBytes) : "—"}` : "—"}
              </span>
              <span className="kv-label">{t("overview.s3Endpoint")}</span>
              <span className="kv-value">
                {data?.s3Endpoint ? <span className="mono">{data.s3Endpoint}</span> : t("overview.s3EndpointUnset")}
              </span>
              <span className="kv-label">{t("overview.versionRegion")}</span>
              <span className="kv-value">{data ? `${data.version} · ${data.region}` : "—"}</span>
              <span className="kv-label">{t("overview.uptime")}</span>
              <span className="kv-value">
                {data ? `${formatUptime(data.uptime)} (${t("overview.startedAt")} ${formatTime(data.startedAt)})` : "—"}
              </span>
            </div>
          </Card>
        </Col>

        <Col xs={24} lg={14}>
          <Card
            title={t("overview.buckets")}
            size="small"
            extra={<Link to="/buckets">{t("overview.allBuckets")}</Link>}
            loading={loading && buckets.length === 0}
          >
            <Table
              rowKey="name"
              size="small"
              dataSource={buckets}
              pagination={{ pageSize: 10, showSizeChanger: true, pageSizeOptions: ["10", "20", "50"] }}
              columns={[
                {
                  title: t("common.name"),
                  dataIndex: "name",
                  render: (name: string) => (
                    <Tooltip title={t("overview.browseObjects")}>
                      <a onClick={() => navigate(`/buckets/${encodeURIComponent(name)}`)}>{name}</a>
                    </Tooltip>
                  ),
                },
                {
                  title: t("overview.access"),
                  dataIndex: "publicRead",
                  width: 110,
                  render: (pub: boolean) => (pub ? <Tag color="blue">{t("common.publicRead")}</Tag> : <Tag>{t("common.private")}</Tag>),
                },
                {
                  title: t("overview.objectCount"),
                  dataIndex: "objects",
                  width: 90,
                  align: "right",
                  render: (n?: number) => (n ?? 0).toLocaleString(),
                },
                {
                  title: t("overview.usedSpace"),
                  dataIndex: "size",
                  width: 110,
                  align: "right",
                  render: (s?: number) => formatSize(s ?? 0),
                },
              ]}
            />
          </Card>
        </Col>
      </Row>
    </div>
  );
};

export default Overview;
