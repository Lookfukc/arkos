import { Button, Card, Col, Descriptions, Empty, Progress, Row, Segmented, Space, Table, Tag, Tooltip } from "antd";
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

  const axisColor = isDark ? "#9ca3af" : "#6b7280";
  const splitLineColor = isDark ? "#262b33" : "#f0f1f3";
  const tooltipBg = isDark ? "#1f2329" : "#ffffff";
  const tooltipBorder = isDark ? "#373e4a" : "#e5e7eb";
  const tooltipText = isDark ? "#f3f4f6" : "#111827";

  const trafficOption = useMemo<EChartsOption>(() => {
    const series = data?.trafficSeries ?? [];
    const labels = series.map((p) => p.label);
    const ingress = series.map((p) => p.ingressBytes);
    const egress = series.map((p) => p.egressBytes);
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
        axisLabel: { color: axisColor, fontSize: 11, formatter: (v: number) => formatSize(v) },
      },
      series: [
        {
          name: "上传流量",
          type: "line",
          smooth: true,
          showSymbol: false,
          data: ingress,
          itemStyle: { color: "#2563eb" },
          lineStyle: { width: 2, color: "#2563eb" },
          areaStyle: { color: "rgba(37, 99, 235, 0.10)" },
        },
        {
          name: "下载流量",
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
  }, [data, axisColor, splitLineColor, tooltipBg, tooltipBorder, tooltipText]);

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
          name: "请求数",
          type: "bar",
          barMaxWidth: 20,
          data: series.map((p) => p.requests),
          itemStyle: { color: "#3b82f6", borderRadius: [3, 3, 0, 0] },
        },
      ],
    };
  }, [data, axisColor, splitLineColor, tooltipBg, tooltipBorder, tooltipText]);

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
          return `${item.name}: <b>${formatSize(Number(item.value ?? 0))}</b> (${item.percent ?? 0}%)`;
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
  }, [data, axisColor, tooltipBg, tooltipBorder, tooltipText]);

  const hasDistData = (data?.bucketDist ?? []).some((b) => b.size > 0);

  const tiles: { label: string; value: string; sub?: string; to?: string; icon: React.ReactNode }[] = [
    {
      label: superUser ? "存储桶" : "可访问存储桶",
      value: String(data?.bucketCount ?? "—"),
      to: "/buckets",
      icon: <DatabaseOutlined />,
    },
    {
      label: "对象总数",
      value: data ? data.objectCount.toLocaleString() : "—",
      icon: <CloudServerOutlined />,
    },
    {
      label: "已用空间",
      value: data ? formatSize(data.usedBytes) : "—",
      sub: data && data.capacityBytes > 0 ? `共 ${formatSize(data.capacityBytes)} · ${usedPercent}%` : undefined,
      icon: <CloudServerOutlined />,
    },
    {
      label: "今日流量",
      value: data ? formatSize((data.todayIngress ?? 0) + (data.todayEgress ?? 0)) : "—",
      sub: data ? `↑ ${formatSize(data.todayIngress ?? 0)} / ↓ ${formatSize(data.todayEgress ?? 0)}` : undefined,
      icon: <SwapOutlined />,
    },
    {
      label: "今日请求",
      value: data ? (data.todayRequests ?? 0).toLocaleString() : "—",
      icon: <ApiOutlined />,
    },
    {
      label: superUser ? "访问密钥" : "我的密钥",
      value: String(data?.accessKeys ?? "—"),
      to: "/keys",
      icon: <KeyOutlined />,
    },
  ];

  return (
    <div>
      <div className="page-head">
        <h2>概览</h2>
        <Space size={8}>
          <Segmented
            size="small"
            value={range}
            onChange={(v) => setRange(v as "24h" | "7d")}
            options={[
              { label: "近 24 小时", value: "24h" },
              { label: "近 7 天", value: "7d" },
            ]}
          />
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            刷新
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

      <Row gutter={[12, 12]} style={{ marginBottom: 12 }}>
        <Col xs={24} lg={14}>
          <Card title="S3 流量趋势" size="small" loading={loading && !data}>
            <EChart option={trafficOption} height={240} />
          </Card>
        </Col>
        <Col xs={24} lg={10}>
          <Card title="S3 请求量" size="small" loading={loading && !data}>
            <EChart option={requestOption} height={240} />
          </Card>
        </Col>
      </Row>

      <Row gutter={[12, 12]}>
        <Col xs={24} lg={10}>
          <Card title="存储桶容量分布" size="small" style={{ marginBottom: 12 }} loading={loading && !data}>
            {hasDistData ? (
              <EChart option={distOption} height={190} />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无对象数据" style={{ margin: "32px 0" }} />
            )}
          </Card>
          <Card title="存储空间与服务状态" size="small" loading={loading && !data}>
            {data && data.capacityBytes > 0 && (
              <Progress
                percent={usedPercent}
                showInfo={false}
                status={usedPercent >= 90 ? "exception" : "normal"}
                style={{ marginBottom: 12 }}
              />
            )}
            <Descriptions
              column={1}
              size="small"
              items={[
                { key: "used", label: "已用 / 可用", children: data ? `${formatSize(data.usedBytes)} / ${data.freeBytes > 0 ? formatSize(data.freeBytes) : "—"}` : "—" },
                { key: "endpoint", label: "S3 地址", children: <span className="mono">{data?.s3Endpoint || "未配置 ARKOS_PUBLIC_URL"}</span> },
                { key: "version", label: "版本 / 区域", children: data ? `${data.version} · ${data.region}` : "—" },
                { key: "uptime", label: "运行时长", children: data ? `${formatUptime(data.uptime)}（启动于 ${formatTime(data.startedAt)}）` : "—" },
              ]}
            />
          </Card>
        </Col>

        <Col xs={24} lg={14}>
          <Card
            title="存储桶"
            size="small"
            extra={<Link to="/buckets">全部存储桶</Link>}
            loading={loading && buckets.length === 0}
          >
            <Table
              rowKey="name"
              size="small"
              dataSource={buckets}
              pagination={{ pageSize: 10, showSizeChanger: true, pageSizeOptions: ["10", "20", "50"] }}
              columns={[
                {
                  title: "名称",
                  dataIndex: "name",
                  render: (name: string) => (
                    <Tooltip title="浏览对象">
                      <a onClick={() => navigate(`/buckets/${encodeURIComponent(name)}`)}>{name}</a>
                    </Tooltip>
                  ),
                },
                {
                  title: "访问权限",
                  dataIndex: "publicRead",
                  width: 96,
                  render: (pub: boolean) => (pub ? <Tag color="blue">公开读</Tag> : <Tag>私有</Tag>),
                },
                {
                  title: "对象数",
                  dataIndex: "objectCount",
                  width: 90,
                  align: "right",
                  render: (n: number) => n.toLocaleString(),
                },
                {
                  title: "已用空间",
                  dataIndex: "size",
                  width: 110,
                  align: "right",
                  render: (s: number) => formatSize(s),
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
