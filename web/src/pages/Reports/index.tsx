import { Button, Card, Col, DatePicker, Dropdown, Empty, Row, Segmented, Space, Table, Tag, Tooltip, message } from "antd";
import {
  DownloadOutlined,
  FileExcelOutlined,
  FileImageOutlined,
  ReloadOutlined,
} from "@ant-design/icons";
import dayjs, { type Dayjs } from "dayjs";
import type { EChartsOption } from "echarts";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import reportService, { type Report, type ReportBucket } from "@/api/service/reportService";
import EChart, { type EChartHandle } from "@/components/EChart";
import { useI18n } from "@/contexts/I18nContext";
import { useThemeContext } from "@/contexts/ThemeContext";
import { formatSize } from "@/utils/formatSize";
import {
  bucketSheet,
  composeReportImage,
  exportReportExcel,
  exportSheetExcel,
  opSheet,
  saveBlob,
  type ChartImage,
} from "@/utils/reportExport";
import "../console.scss";

const DAY = "YYYY-MM-DD";
const PIE_COLORS = ["#2563eb", "#0ea5e9", "#10b981", "#f59e0b", "#6366f1", "#f43f5e", "#64748b", "#14b8a6"];

type Preset = "today" | "7d" | "30d" | "custom";
type Metric = "requests" | "ingressBytes" | "egressBytes";

/** 坐标轴上的请求数：一万以内原样写，再往上用 k、M、G */
function compact(n: number): string {
  if (n >= 1e9) return `${(n / 1e9).toFixed(1).replace(/\.0$/, "")}G`;
  if (n >= 1e6) return `${(n / 1e6).toFixed(1).replace(/\.0$/, "")}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1).replace(/\.0$/, "")}k`;
  return n.toLocaleString();
}

const Reports: React.FC = () => {
  const { t, locale } = useI18n();
  const { isDark } = useThemeContext();
  const [preset, setPreset] = useState<Preset>("today");
  const [range, setRange] = useState<[Dayjs, Dayjs] | null>(null);
  const [metric, setMetric] = useState<Metric>("requests");
  const [data, setData] = useState<Report | null>(null);
  const [loading, setLoading] = useState(false);
  const [exporting, setExporting] = useState(false);

  const trafficRef = useRef<EChartHandle>(null);
  const requestRef = useRef<EChartHandle>(null);
  const bucketRef = useRef<EChartHandle>(null);
  const opRef = useRef<EChartHandle>(null);

  // 今天不传日期，按服务器的日历算；其余按浏览器这里的今天往前数
  const query = useMemo<{ from?: string; to?: string } | null>(() => {
    const today = dayjs();
    if (preset === "custom") {
      return range ? { from: range[0].format(DAY), to: range[1].format(DAY) } : null;
    }
    if (preset === "7d") return { from: today.subtract(6, "day").format(DAY), to: today.format(DAY) };
    if (preset === "30d") return { from: today.subtract(29, "day").format(DAY), to: today.format(DAY) };
    return {};
  }, [preset, range]);

  const load = useCallback(async () => {
    if (!query) return;
    setLoading(true);
    try {
      const res = await reportService.get(query.from, query.to);
      if (res?.code === 200 && res.data) setData(res.data);
    } finally {
      setLoading(false);
    }
  }, [query]);

  useEffect(() => {
    void load();
    // 范围里带着今天的时候，数字还在涨，半分钟刷一次
    const timer = window.setInterval(() => void load(), 30000);
    return () => window.clearInterval(timer);
  }, [load]);

  const onPreset = (v: Preset) => {
    setPreset(v);
    // 第一次切到自定义，先给最近七天，省得表格空着
    if (v === "custom" && !range) setRange([dayjs().subtract(6, "day"), dayjs()]);
  };

  const axisColor = isDark ? "#a1a1aa" : "#667085";
  const splitLineColor = isDark ? "#222328" : "#f0f2f5";
  const tooltipBase = {
    backgroundColor: isDark ? "#18191e" : "#ffffff",
    borderColor: isDark ? "#27272a" : "#e4e7ec",
    textStyle: { color: isDark ? "#f4f4f5" : "#101828", fontSize: 12 },
  };
  const pageBg = isDark ? "#18191e" : "#ffffff";
  const exportColors = { bg: pageBg, text: isDark ? "#f4f4f5" : "#101828", sub: axisColor };

  const series = data?.series ?? [];
  const buckets = data?.buckets ?? [];
  const ops = data?.ops ?? [];
  const hasTraffic = series.some((p) => p.ingressBytes > 0 || p.egressBytes > 0);

  const trafficOption = useMemo<EChartsOption>(() => {
    return {
      tooltip: {
        trigger: "axis",
        ...tooltipBase,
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
        data: series.map((p) => p.label),
        axisLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11, hideOverlap: true },
      },
      yAxis: {
        type: "value",
        splitLine: { lineStyle: { color: splitLineColor } },
        // 一点流量都没有时纵轴全是 0B，不如不标
        axisLabel: { show: hasTraffic, color: axisColor, fontSize: 11, formatter: (v: number) => formatSize(v) },
      },
      series: [
        {
          name: t("reports.uploadTraffic"),
          type: "line",
          smooth: true,
          showSymbol: false,
          data: series.map((p) => p.ingressBytes),
          itemStyle: { color: "#2563eb" },
          lineStyle: { width: 2, color: "#2563eb" },
          areaStyle: { color: "rgba(37, 99, 235, 0.10)" },
        },
        {
          name: t("reports.downloadTraffic"),
          type: "line",
          smooth: true,
          showSymbol: false,
          data: series.map((p) => p.egressBytes),
          itemStyle: { color: "#10b981" },
          lineStyle: { width: 2, color: "#10b981" },
          areaStyle: { color: "rgba(16, 185, 129, 0.10)" },
        },
      ],
    };
    // tooltipBase 随主题变，拆开来列进依赖里
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [series, hasTraffic, axisColor, splitLineColor, isDark, t]);

  const requestOption = useMemo<EChartsOption>(() => {
    return {
      tooltip: { trigger: "axis", ...tooltipBase },
      grid: { top: 24, left: 12, right: 12, bottom: 8, containLabel: true },
      xAxis: {
        type: "category",
        data: series.map((p) => p.label),
        axisLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11, hideOverlap: true },
      },
      yAxis: {
        type: "value",
        minInterval: 1,
        splitLine: { lineStyle: { color: splitLineColor } },
        axisLabel: { color: axisColor, fontSize: 11 },
      },
      series: [
        {
          name: t("reports.requests"),
          type: "bar",
          barMaxWidth: 18,
          data: series.map((p) => p.requests),
          itemStyle: { color: "#3b82f6", borderRadius: [3, 3, 0, 0] },
        },
      ],
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [series, axisColor, splitLineColor, isDark, t]);

  const metricOf = (b: ReportBucket) =>
    metric === "requests" ? b.requests : metric === "ingressBytes" ? b.ingressBytes : b.egressBytes;
  const fmtMetric = (v: number) => (metric === "requests" ? v.toLocaleString(locale) : formatSize(v));
  const metricLabel =
    metric === "requests" ? t("reports.metricRequests") : metric === "ingressBytes" ? t("reports.metricUpload") : t("reports.metricDownload");

  const bucketOption = useMemo<EChartsOption>(() => {
    // 横向柱状图从下往上画，倒过来让排第一的在最上面
    const rows = buckets.slice(0, 10).reverse();
    return {
      tooltip: {
        trigger: "axis",
        axisPointer: { type: "shadow" },
        ...tooltipBase,
        formatter: (params: unknown) => {
          const item = (Array.isArray(params) ? params[0] : params) as
            | { marker?: string; name?: string; value?: number }
            | undefined;
          return item ? `${item.marker ?? ""}${item.name}: <b>${fmtMetric(Number(item.value ?? 0))}</b>` : "";
        },
      },
      grid: { top: 12, left: 12, right: 32, bottom: 8, containLabel: true },
      xAxis: {
        type: "value",
        splitLine: { lineStyle: { color: splitLineColor } },
        axisLabel: {
          color: axisColor,
          fontSize: 11,
          formatter: (v: number) => (metric === "requests" ? compact(v) : formatSize(v)),
        },
      },
      yAxis: {
        type: "category",
        data: rows.map((b) => b.name),
        axisLine: { show: false },
        axisTick: { show: false },
        axisLabel: { color: axisColor, fontSize: 11, width: 120, overflow: "truncate" },
      },
      series: [
        {
          type: "bar",
          barMaxWidth: 18,
          data: rows.map((b) => metricOf(b)),
          itemStyle: { color: "#3b82f6", borderRadius: [0, 3, 3, 0] },
          label: {
            show: true,
            position: "right",
            color: axisColor,
            fontSize: 11,
            formatter: (p: { value?: unknown }) => fmtMetric(Number(p.value ?? 0)),
          },
        },
      ],
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [buckets, metric, axisColor, splitLineColor, isDark, locale]);

  const opOption = useMemo<EChartsOption>(() => {
    return {
      color: PIE_COLORS,
      tooltip: {
        trigger: "item",
        ...tooltipBase,
        formatter: (p: unknown) => {
          const item = p as { name?: string; value?: number; percent?: number };
          return `${item.name}: <b>${Number(item.value ?? 0).toLocaleString(locale)}</b> (${item.percent ?? 0}%)`;
        },
      },
      legend: {
        type: "scroll",
        orient: "vertical",
        right: 0,
        top: "middle",
        textStyle: { color: axisColor, fontSize: 12 },
      },
      series: [
        {
          type: "pie",
          radius: ["48%", "74%"],
          center: ["33%", "50%"],
          label: { show: false },
          data: ops.map((o) => ({ name: o.op, value: o.requests })),
        },
      ],
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [ops, axisColor, isDark, locale]);

  const num = (v: number) => v.toLocaleString(locale);
  const fileBase = data ? `arkos-report-${data.from.replace(/-/g, "")}-${data.to.replace(/-/g, "")}` : "arkos-report";
  // 图下面的说明行：时间范围在前，每张图再带一两个自己的数
  const periodLine = data ? `${t("reports.period")}: ${data.from} ~ ${data.to}` : "";
  const requestSummary = data
    ? data.peak
      ? `${t("reports.requests")}: ${num(data.totals.requests)}    ${t("reports.peak")}: ${t("reports.peakAt", { n: data.peak.requests, time: data.peak.label })}`
      : `${t("reports.requests")}: ${num(data.totals.requests)}`
    : "";
  const trafficSummary = data
    ? `${t("reports.uploadTraffic")}: ${formatSize(data.totals.ingressBytes)}    ${t("reports.downloadTraffic")}: ${formatSize(data.totals.egressBytes)}`
    : "";

  /** 整份报表存成一张长图：四张图连同标题、时间范围和合计 */
  const exportImage = async () => {
    if (!data) return;
    const take = (title: string, ref: React.RefObject<EChartHandle | null>): ChartImage | null => {
      const url = ref.current?.getImage({ backgroundColor: pageBg });
      return url ? { title, url } : null;
    };
    const charts = [
      take(t("reports.trafficTrend"), trafficRef),
      take(t("reports.requestVolume"), requestRef),
      take(t("reports.bucketRank"), bucketRef),
      take(t("reports.opDist"), opRef),
    ].filter((c): c is ChartImage => c !== null);
    if (!charts.length) return;
    setExporting(true);
    try {
      const blob = await composeReportImage(
        {
          title: t("reports.imageTitle"),
          lines: [periodLine, trafficSummary, requestSummary],
        },
        charts,
        exportColors,
      );
      saveBlob(blob, `${fileBase}.png`);
    } catch {
      message.error(t("reports.exportFailed"));
    } finally {
      setExporting(false);
    }
  };

  /** 整份报表存成一个 Excel */
  const exportExcel = () => {
    if (!data) return;
    try {
      exportReportExcel(data, t, `${fileBase}.xlsx`);
    } catch {
      message.error(t("reports.exportFailed"));
    }
  };

  /** 单独下载一张图：标题、时间范围、一两行说明，加上这张图 */
  const saveChart = async (title: string, ref: React.RefObject<EChartHandle | null>, slug: string, lines: string[]) => {
    const url = ref.current?.getImage({ backgroundColor: pageBg });
    if (!url) {
      message.error(t("reports.exportFailed"));
      return;
    }
    setExporting(true);
    try {
      const blob = await composeReportImage({ title: t("reports.imageTitle"), lines: [periodLine, ...lines] }, [{ title, url }], exportColors);
      saveBlob(blob, `${fileBase}-${slug}.png`);
    } catch {
      message.error(t("reports.exportFailed"));
    } finally {
      setExporting(false);
    }
  };

  /** 单独下载一张明细表：Excel 里只有这一个工作表 */
  const saveTable = (kind: "buckets" | "ops") => {
    if (!data) return;
    try {
      exportSheetExcel(
        kind === "buckets" ? bucketSheet(data, t) : opSheet(data, t),
        t(kind === "buckets" ? "reports.bucketTable" : "reports.opTable"),
        `${fileBase}-${kind}.xlsx`,
      );
    } catch {
      message.error(t("reports.exportFailed"));
    }
  };

  // 放在每张卡片右上角的下载按钮：图存成 PNG，表存成 Excel
  const downloadBtn = (chart: boolean, disabled: boolean, onClick: () => void) => (
    <Tooltip title={chart ? t("reports.downloadChart") : t("reports.downloadTable")}>
      <Button
        type="text"
        size="small"
        aria-label={chart ? t("reports.downloadChart") : t("reports.downloadTable")}
        icon={<DownloadOutlined />}
        disabled={disabled || exporting}
        onClick={onClick}
      />
    </Tooltip>
  );

  const tiles: { label: string; value: string; sub?: string }[] = [
    { label: t("reports.uploadTraffic"), value: data ? formatSize(data.totals.ingressBytes) : "—" },
    { label: t("reports.downloadTraffic"), value: data ? formatSize(data.totals.egressBytes) : "—" },
    {
      label: t("reports.requests"),
      value: data ? num(data.totals.requests) : "—",
      sub: data?.peak ? t("reports.peakAt", { n: data.peak.requests, time: data.peak.label }) : undefined,
    },
  ];

  return (
    <div>
      <div className="page-head">
        <div>
          <h2>{t("reports.title")}</h2>
          <p>{t("reports.subtitle")}</p>
        </div>
        <Space size={8} wrap>
          <Segmented
            size="small"
            value={preset}
            onChange={(v) => onPreset(v as Preset)}
            options={[
              { label: t("reports.today"), value: "today" },
              { label: t("reports.last7d"), value: "7d" },
              { label: t("reports.last30d"), value: "30d" },
              { label: t("reports.custom"), value: "custom" },
            ]}
          />
          {preset === "custom" && (
            <DatePicker.RangePicker
              size="small"
              value={range}
              allowClear={false}
              disabledDate={(d) => d.isAfter(dayjs(), "day")}
              onChange={(v) => setRange(v?.[0] && v?.[1] ? [v[0], v[1]] : null)}
            />
          )}
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}
          </Button>
          <Dropdown
            menu={{
              items: [
                { key: "image", icon: <FileImageOutlined />, label: t("reports.exportImage") },
                { key: "excel", icon: <FileExcelOutlined />, label: t("reports.exportExcel") },
              ],
              onClick: ({ key }) => {
                if (key === "image") void exportImage();
                else exportExcel();
              },
            }}
          >
            <Button type="primary" icon={<DownloadOutlined />} loading={exporting} disabled={!data}>
              {t("reports.export")}
            </Button>
          </Dropdown>
        </Space>
      </div>

      <div className="kpi-grid">
        {tiles.map((tile) => (
          <div key={tile.label} className="kpi-tile">
            <div className="kpi-label">{tile.label}</div>
            <div className="kpi-value">{tile.value}</div>
            {tile.sub && <div className="kpi-sub">{tile.sub}</div>}
          </div>
        ))}
      </div>

      <Row gutter={[14, 14]}>
        <Col xs={24} lg={14}>
          <Card
            title={t("reports.trafficTrend")}
            size="small"
            loading={loading && !data}
            style={{ marginBottom: 14 }}
            extra={downloadBtn(true, !data || !hasTraffic, () =>
              void saveChart(t("reports.trafficTrend"), trafficRef, "traffic", [trafficSummary]),
            )}
          >
            {hasTraffic || !data ? (
              <EChart ref={trafficRef} option={trafficOption} height={250} />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("reports.noData")} style={{ margin: "56px 0" }} />
            )}
          </Card>
        </Col>
        <Col xs={24} lg={10}>
          <Card
            title={t("reports.requestVolume")}
            size="small"
            loading={loading && !data}
            extra={downloadBtn(true, !data, () =>
              void saveChart(t("reports.requestVolume"), requestRef, "requests", [requestSummary]),
            )}
          >
            <EChart ref={requestRef} option={requestOption} height={250} />
          </Card>
        </Col>
      </Row>

      <Row gutter={[14, 14]} style={{ marginBottom: 14 }}>
        <Col xs={24} lg={12}>
          <Card
            title={t("reports.bucketRank")}
            size="small"
            loading={loading && !data}
            extra={
              <Space size={4}>
                <Segmented
                  size="small"
                  value={metric}
                  onChange={(v) => setMetric(v as Metric)}
                  options={[
                    { label: t("reports.metricRequests"), value: "requests" },
                    { label: t("reports.metricUpload"), value: "ingressBytes" },
                    { label: t("reports.metricDownload"), value: "egressBytes" },
                  ]}
                />
                {downloadBtn(true, !buckets.length, () =>
                  void saveChart(t("reports.bucketRank"), bucketRef, "buckets", [`${t("reports.metric")}: ${metricLabel}`]),
                )}
              </Space>
            }
          >
            {buckets.length ? (
              <EChart ref={bucketRef} option={bucketOption} height={270} />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("reports.noData")} style={{ margin: "72px 0" }} />
            )}
          </Card>
        </Col>
        <Col xs={24} lg={12}>
          <Card
            title={t("reports.opDist")}
            size="small"
            loading={loading && !data}
            extra={downloadBtn(true, !ops.length, () => void saveChart(t("reports.opDist"), opRef, "ops", [requestSummary]))}
          >
            {ops.length ? (
              <EChart ref={opRef} option={opOption} height={270} />
            ) : (
              <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t("reports.noData")} style={{ margin: "72px 0" }} />
            )}
          </Card>
        </Col>
      </Row>

      {/* 明细表两列排：1280 宽的窗口里每张表也有 490 左右，操作名不会被截断 */}
      <Row gutter={[14, 14]}>
        <Col xs={24} lg={12}>
          <Card
            title={t("reports.bucketTable")}
            size="small"
            loading={loading && !data}
            style={{ marginBottom: 14 }}
            extra={downloadBtn(false, !buckets.length, () => saveTable("buckets"))}
          >
            <Table
              rowKey="name"
              size="small"
              dataSource={buckets}
              pagination={{ pageSize: 8, hideOnSinglePage: true }}
              columns={[
                {
                  title: t("common.name"),
                  dataIndex: "name",
                  render: (name: string, row: ReportBucket) => (
                    <>
                      {name}
                      {row.partial && (
                        <Tag style={{ marginLeft: 8 }}>{t("只统计你有权限查看的部分")}</Tag>
                      )}
                    </>
                  ),
                },
                { title: t("reports.requests"), dataIndex: "requests", align: "right", render: (v: number) => num(v) },
                { title: t("reports.uploadTraffic"), dataIndex: "ingressBytes", align: "right", render: (v: number) => formatSize(v) },
                { title: t("reports.downloadTraffic"), dataIndex: "egressBytes", align: "right", render: (v: number) => formatSize(v) },
                { title: t("overview.objectCount"), dataIndex: "objects", align: "right", render: (v: number) => num(v) },
                { title: t("reports.size"), dataIndex: "size", align: "right", render: (v: number) => formatSize(v) },
              ]}
            />
          </Card>
        </Col>
        <Col xs={24} lg={12}>
          <Card
            title={t("reports.opTable")}
            size="small"
            loading={loading && !data}
            extra={downloadBtn(false, !ops.length, () => saveTable("ops"))}
          >
            <Table
              rowKey="op"
              size="small"
              dataSource={ops}
              pagination={{ pageSize: 10, hideOnSinglePage: true }}
              columns={[
                // 操作名有的很长（CompleteMultipartUpload），名称列占四成，放不下时换行，不截断
                { title: t("common.name"), dataIndex: "op", width: "40%" },
                { title: t("reports.requests"), dataIndex: "requests", align: "right", render: (v: number) => num(v) },
                { title: t("reports.uploadTraffic"), dataIndex: "ingressBytes", align: "right", render: (v: number) => formatSize(v) },
                { title: t("reports.downloadTraffic"), dataIndex: "egressBytes", align: "right", render: (v: number) => formatSize(v) },
              ]}
            />
          </Card>
        </Col>
      </Row>
    </div>
  );
};

export default Reports;
