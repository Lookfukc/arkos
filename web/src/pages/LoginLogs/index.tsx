import { Button, Card, Space, Table, Tag, Typography, message } from "antd";
import { ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import logService from "@/api/service/logService";
import type { LoginLog, PageData, ReqPage } from "@/types";
import { formatTime } from "@/utils/time";
import { loginReason } from "@/utils/logText";
import "../console.scss";
import { useI18n } from "@/contexts/I18nContext";

// 登录记录：谁在什么时候用哪个 IP 登进来过、失败的原因是什么。超级管理员看所有人的，普通用户只看自己的。
// 记录保留 180 天，过期由服务端自动清理。
const LoginLogs: React.FC = () => {
  const { t, locale } = useI18n();
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<LoginLog[]>([]);
  const [total, setTotal] = useState(0);
  const [query, setQuery] = useState<ReqPage>({ page: 1, pageSize: 10 });
  const [loading, setLoading] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await logService.logins(query);
      if (res?.code === 200 && res.data) {
        const page = res.data as PageData<LoginLog>;
        setRows(page.rows ?? []);
        setTotal(page.total ?? 0);
      } else if (res) {
        messageApi.error(res.msg || t("读取登录记录失败"));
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
          {t("登录记录")}<Typography.Text type="secondary" className="card-subtitle">
            {t("保留 180 天")}</Typography.Text>
        </Space>
      }
      extra={
        <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
          {t("common.refresh")}</Button>
      }
    >
      {contextHolder}
      <Table<LoginLog>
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
        scroll={{ x: 960 }}
        columns={[
          { title: t("登录名"), dataIndex: "userName", width: 130, render: (v: string) => <span className="mono">{v}</span> },
          {
            title: t("结果"),
            dataIndex: "status",
            width: 80,
            render: (status: number) =>
              status === 1 ? <Tag color="success">{t("成功")}</Tag> : <Tag color="error">{t("失败")}</Tag>,
          },
          {
            // 失败原因就那么几句，放不下时换行，不省略
            title: t("失败原因"),
            dataIndex: "errorMsg",
            render: (v: string) => loginReason(locale, v) || "—",
          },
          { title: "IP", dataIndex: "ip", width: 120, render: (v: string) => <span className="mono">{v}</span> },
          { title: t("浏览器"), dataIndex: "browser", width: 110, ellipsis: true, render: (v: string) => v || "—" },
          { title: t("平台"), dataIndex: "platform", width: 110, ellipsis: true, render: (v: string) => v || "—" },
          { title: t("时间"), dataIndex: "createTime", width: 165, render: (v: string) => formatTime(v) },
        ]}
      />
    </Card>
  );
};

export default LoginLogs;
