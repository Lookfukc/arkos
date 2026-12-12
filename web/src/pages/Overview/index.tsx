import { Button, Card, Col, Descriptions, Progress, Row, Table, Tag, Tooltip } from "antd";
import { CloudServerOutlined, DatabaseOutlined, KeyOutlined, ReloadOutlined, TeamOutlined, UsergroupAddOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import bucketService from "@/api/service/bucketService";
import overviewService from "@/api/service/overviewService";
import { useAuthStore } from "@/stores";
import type { Bucket, Overview as OverviewData } from "@/types";
import { formatSize } from "@/utils/formatSize";
import { isSuperAdmin } from "@/utils/perm";
import { formatTime, formatUptime } from "@/utils/time";
import "../console.scss";

const Overview: React.FC = () => {
  const navigate = useNavigate();
  const me = useAuthStore((s) => s.user);
  const superUser = isSuperAdmin(me);
  const [data, setData] = useState<OverviewData | null>(null);
  const [buckets, setBuckets] = useState<Bucket[]>([]);
  const [loading, setLoading] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const [overview, list] = await Promise.all([overviewService.get(), bucketService.list()]);
      if (overview?.code === 200 && overview.data) setData(overview.data);
      if (list?.code === 200 && Array.isArray(list.data)) setBuckets(list.data);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
    // 数字会随着上传变化，隔一会儿刷一次
    const timer = window.setInterval(() => void load(), 15000);
    return () => window.clearInterval(timer);
  }, [load]);

  const usedPercent =
    data && data.capacityBytes > 0
      ? Math.min(100, Math.round((data.usedBytes / data.capacityBytes) * 1000) / 10)
      : 0;

  // 普通用户看到的是自己有权限的那部分：能访问的桶、自己名下的密钥
  const tiles: { label: string; value: string; sub?: string; to?: string; superOnly?: boolean; icon: React.ReactNode }[] = [
    {
      label: superUser ? "存储桶" : "可访问的存储桶",
      value: String(data?.bucketCount ?? "—"),
      to: "/buckets",
      icon: <DatabaseOutlined />,
    },
    {
      label: "对象",
      value: data ? data.objectCount.toLocaleString() : "—",
      icon: <CloudServerOutlined />,
    },
    {
      label: "已用空间",
      value: data ? formatSize(data.usedBytes) : "—",
      sub: data && data.capacityBytes > 0 ? `共 ${formatSize(data.capacityBytes)} · 已用 ${usedPercent}%` : undefined,
      icon: <CloudServerOutlined />,
    },
    {
      label: superUser ? "访问密钥" : "我的访问密钥",
      value: String(data?.accessKeys ?? "—"),
      to: "/keys",
      icon: <KeyOutlined />,
    },
    { label: "用户", value: String(data?.users ?? "—"), to: "/users", icon: <TeamOutlined />, superOnly: true },
    { label: "用户组", value: String(data?.groups ?? "—"), to: "/groups", icon: <UsergroupAddOutlined />, superOnly: true },
  ];

  return (
    <div>
      <div className="page-head">
        <h2>概览</h2>
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
          刷新
        </Button>
      </div>

      <div className="kpi-grid">
        {tiles
          .filter((tile) => !tile.superOnly || superUser)
          .map((tile) => {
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

      <Row gutter={[12, 12]}>
        <Col xs={24} lg={9}>
          <Card title="存储空间" loading={loading && !data}>
            <Progress percent={usedPercent} showInfo={false} status={usedPercent >= 90 ? "exception" : "normal"} />
            <Descriptions
              column={1}
              size="small"
              items={[
                { key: "used", label: "已用", children: data ? formatSize(data.usedBytes) : "—" },
                { key: "free", label: "可用", children: data ? formatSize(data.freeBytes) : "—" },
                { key: "endpoint", label: "S3 地址", children: <span className="mono">{data?.s3Endpoint || "未配置 ARKOS_PUBLIC_URL"}</span> },
                { key: "region", label: "区域", children: <span className="mono">{data?.region || "—"}</span> },
                { key: "version", label: "版本", children: data?.version || "—" },
                // 六个数字块正好排满一行，运行时长放在这里，不然会单独掉到第二行
                {
                  key: "uptime",
                  label: "运行时长",
                  children: data ? `${formatUptime(data.uptime)}（启动于 ${formatTime(data.startedAt)}）` : "—",
                },
              ]}
            />
          </Card>
        </Col>
        <Col xs={24} lg={15}>
          <Card
            title="存储桶"
            loading={loading && !data}
            extra={
              <Link to="/buckets">
                <Button type="link" size="small">
                  管理存储桶
                </Button>
              </Link>
            }
          >
            <Table<Bucket>
              rowKey="name"
              size="small"
              dataSource={buckets}
              pagination={{ defaultPageSize: 10, hideOnSinglePage: true }}
              locale={{ emptyText: "还没有存储桶" }}
              onRow={(record) => ({
                onClick: () => navigate(`/buckets/${encodeURIComponent(record.name)}`),
                style: { cursor: "pointer" },
              })}
              columns={[
                {
                  title: "名称",
                  dataIndex: "name",
                  render: (name: string) => (
                    <Tooltip title="点进去浏览文件">
                      <span className="obj-name">
                        <DatabaseOutlined />
                        <span>{name}</span>
                      </span>
                    </Tooltip>
                  ),
                },
                {
                  title: "对象数",
                  dataIndex: "objects",
                  width: 100,
                  align: "right",
                  render: (n: number) => n.toLocaleString(),
                },
                {
                  title: "大小",
                  dataIndex: "size",
                  width: 110,
                  align: "right",
                  render: (n: number) => formatSize(n),
                },
                {
                  title: "访问级别",
                  dataIndex: "publicRead",
                  width: 110,
                  render: (publicRead: boolean) =>
                    publicRead ? <Tag color="blue">公开读</Tag> : <Tag>私有</Tag>,
                },
                {
                  title: "创建时间",
                  dataIndex: "createTime",
                  width: 170,
                  render: (t: string) => formatTime(t),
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
