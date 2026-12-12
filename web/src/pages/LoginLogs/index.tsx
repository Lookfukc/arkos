import { Button, Card, Space, Table, Tag, Typography, message } from "antd";
import { ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import logService from "@/api/service/logService";
import type { LoginLog, PageData, ReqPage } from "@/types";
import { formatTime } from "@/utils/time";
import "../console.scss";

// 登录记录：谁在什么时候用哪个 IP 登进来过、失败的原因是什么。超级管理员看所有人的，普通用户只看自己的。
// 记录保留 180 天，过期由服务端自动清理。
const LoginLogs: React.FC = () => {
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
        messageApi.error(res.msg || "读取登录记录失败");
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
          登录记录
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
          showTotal: (n) => `共 ${n} 条`,
          onChange: (page, pageSize) => setQuery((q) => ({ page: pageSize === q.pageSize ? page : 1, pageSize })),
        }}
        scroll={{ x: 900 }}
        columns={[
          { title: "登录名", dataIndex: "userName", width: 180, render: (v: string) => <span className="mono">{v}</span> },
          {
            title: "结果",
            dataIndex: "status",
            width: 90,
            render: (status: number) =>
              status === 1 ? <Tag color="success">成功</Tag> : <Tag color="error">失败</Tag>,
          },
          {
            title: "失败原因",
            dataIndex: "errorMsg",
            ellipsis: true,
            render: (v: string) => v || "—",
          },
          { title: "IP", dataIndex: "ip", width: 150, render: (v: string) => <span className="mono">{v}</span> },
          { title: "浏览器", dataIndex: "browser", width: 180, ellipsis: true, render: (v: string) => v || "—" },
          { title: "平台", dataIndex: "platform", width: 150, ellipsis: true, render: (v: string) => v || "—" },
          { title: "时间", dataIndex: "createTime", width: 180, render: (t: string) => formatTime(t) },
        ]}
      />
    </Card>
  );
};

export default LoginLogs;
