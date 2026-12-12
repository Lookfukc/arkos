import { Button, Card, Space, Table, Tag, Tooltip, Typography, message } from "antd";
import { ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import logService from "@/api/service/logService";
import type { OpLog, PageData, ReqPage } from "@/types";
import { formatTime } from "@/utils/time";
import "../console.scss";

// 服务端把分享链接的到期时间按 RFC3339 原样写在详情里（2026-12-12T00:42:44+08:00），换成本地时间读起来顺一点
const RFC3339 = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[+-]\d{2}:\d{2}|Z)/g;
const prettyDetail = (v: string) => v.replace(RFC3339, (t) => formatTime(t));

// 操作记录：在控制台里做过的每个会改动数据的动作（建桶、删文件、发密钥……）。
// 超级管理员看所有人的，普通用户只看自己的。记录保留 180 天，过期由服务端自动清理。
const OpLogs: React.FC = () => {
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<OpLog[]>([]);
  const [total, setTotal] = useState(0);
  const [query, setQuery] = useState<ReqPage>({ page: 1, pageSize: 10 });
  const [loading, setLoading] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await logService.ops(query);
      if (res?.code === 200 && res.data) {
        const page = res.data as PageData<OpLog>;
        setRows(page.rows ?? []);
        setTotal(page.total ?? 0);
      } else if (res) {
        messageApi.error(res.msg || "读取操作记录失败");
      }
    } finally {
      setLoading(false);
    }
  }, [query, messageApi]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <Card
      title={
        <Space>
          操作记录
          <Typography.Text type="secondary" className="card-subtitle">
            保留 180 天
          </Typography.Text>
        </Space>
      }
      extra={
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
          刷新
        </Button>
      }
    >
      {contextHolder}
      <Table<OpLog>
        rowKey="id"
        size="middle"
        loading={loading}
        dataSource={rows}
        pagination={{
          current: query.page,
          pageSize: query.pageSize,
          total,
          showSizeChanger: true,
          showTotal: (n) => `共 ${n} 条`,
          onChange: (page, pageSize) => setQuery((q) => ({ page: pageSize === q.pageSize ? page : 1, pageSize })),
        }}
        scroll={{ x: 900 }}
        columns={[
          { title: "操作人", dataIndex: "userName", width: 160, render: (v: string) => <span className="mono">{v}</span> },
          {
            title: "动作",
            dataIndex: "action",
            width: 170,
            render: (action: string) => (action ? <Tag>{action}</Tag> : "—"),
          },
          {
            title: "对象",
            dataIndex: "target",
            width: 260,
            ellipsis: true,
            render: (v: string) => <span className="mono">{v || "—"}</span>,
          },
          {
            title: "详情",
            dataIndex: "detail",
            ellipsis: true,
            render: (v: string) => {
              if (!v) return "—";
              const text = prettyDetail(v);
              return (
                <Tooltip title={<span className="mono">{text}</span>} placement="topLeft">
                  <span className="mono">{text}</span>
                </Tooltip>
              );
            },
          },
          { title: "IP", dataIndex: "ip", width: 150, render: (v: string) => <span className="mono">{v}</span> },
          { title: "时间", dataIndex: "createTime", width: 180, render: (t: string) => formatTime(t) },
        ]}
      />
    </Card>
  );
};

export default OpLogs;
