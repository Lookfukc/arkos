import { Button, Card, Space, Table, Tag, Tooltip, Typography, message } from "antd";
import { ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import logService from "@/api/service/logService";
import type { OpLog, PageData, ReqPage } from "@/types";
import { formatTime } from "@/utils/time";
import { auditAction, auditDetail } from "@/utils/logText";
import "../console.scss";
import { useI18n } from "@/contexts/I18nContext";

// 操作记录：在控制台里做过的每个会改动数据的动作（建桶、删文件、发密钥……）。
// 超级管理员看所有人的，普通用户只看自己的。记录保留 180 天，过期由服务端自动清理。
const OpLogs: React.FC = () => {
  const { t, locale } = useI18n();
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
        messageApi.error(res.msg || t("读取操作记录失败"));
      }
    } finally {
      setLoading(false);
    }
  }, [query, messageApi, t]);

  useEffect(() => {
    void load();
  }, [load]);

  return (
    <Card
      title={
        <Space>
          {t("操作记录")}<Typography.Text type="secondary" className="card-subtitle">
            {t("保留 180 天")}</Typography.Text>
        </Space>
      }
      extra={
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
          {t("common.refresh")}</Button>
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
          showTotal: (n) => t("共 {n} 条", { n: n }),
          onChange: (page, pageSize) => setQuery((q) => ({ page: pageSize === q.pageSize ? page : 1, pageSize })),
        }}
        scroll={{ x: 900 }}
        columns={[
          { title: t("操作人"), dataIndex: "userName", width: 110, render: (v: string) => <span className="mono">{v}</span> },
          {
            title: t("动作"),
            dataIndex: "action",
            width: 150,
            render: (action: string) => (action ? <Tag>{auditAction(locale, action)}</Tag> : "—"),
          },
          {
            title: t("对象"),
            dataIndex: "target",
            width: 190,
            ellipsis: true,
            render: (v: string) => <span className="mono">{v || "—"}</span>,
          },
          {
            title: t("详情"),
            dataIndex: "detail",
            ellipsis: true,
            render: (v: string, record) => {
              const text = auditDetail(locale, record.action, v);
              if (!text) return "—";
              return (
                <Tooltip title={<span className="mono">{text}</span>} placement="topLeft">
                  <span className="mono">{text}</span>
                </Tooltip>
              );
            },
          },
          { title: "IP", dataIndex: "ip", width: 130, render: (v: string) => <span className="mono">{v}</span> },
          { title: t("时间"), dataIndex: "createTime", width: 165, render: (v: string) => formatTime(v) },
        ]}
      />
    </Card>
  );
};

export default OpLogs;
