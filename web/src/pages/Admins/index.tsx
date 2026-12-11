import {
  Button,
  Card,
  Form,
  Input,
  Modal,
  Popconfirm,
  Space,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
  type TableProps,
} from "antd";
import { KeyOutlined, PlusOutlined, ReloadOutlined, SafetyCertificateOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import adminService from "@/api/service/adminService";
import { useAuthStore } from "@/stores";
import type { Admin } from "@/types";
import { randomPassword } from "@/utils";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface CreateForm {
  userName: string;
  password: string;
  nickName: string;
  realName: string;
}

const Admins: React.FC = () => {
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<Admin[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [resetting, setResetting] = useState<Admin | null>(null);
  const me = useAuthStore((s) => s.user);
  const [createForm] = Form.useForm<CreateForm>();
  const [resetForm] = Form.useForm<{ password: string }>();

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await adminService.list();
      if (res?.code === 200 && Array.isArray(res.data)) setRows(res.data);
      else if (res) messageApi.error(res.msg || "读取管理员失败");
    } finally {
      setLoading(false);
    }
  }, [messageApi]);

  useEffect(() => {
    void load();
  }, [load]);

  const onCreate = async (values: CreateForm) => {
    setSaving(true);
    try {
      const res = await adminService.create({
        userName: values.userName.trim().toLowerCase(),
        password: values.password,
        nickName: values.nickName?.trim() || "",
        realName: values.realName?.trim() || "",
      });
      if (res?.code === 200) {
        messageApi.success("管理员已创建，对方首次登录时要改密码");
        setCreateOpen(false);
        createForm.resetFields();
        void load();
      } else if (res) {
        messageApi.error(res.msg || "创建失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onToggle = async (row: Admin, enabled: boolean) => {
    const res = await adminService.update(row.id, { status: enabled ? 1 : 0 });
    if (res?.code === 200) void load();
    else messageApi.error(res?.msg || "修改失败");
  };

  const onReset = async (values: { password: string }) => {
    if (!resetting) return;
    setSaving(true);
    try {
      const res = await adminService.resetPassword(resetting.id, values.password);
      if (res?.code === 200) {
        messageApi.success("密码已重置，对方下次登录时要改密码");
        setResetting(null);
        resetForm.resetFields();
      } else if (res) {
        messageApi.error(res.msg || "重置失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onDelete = async (row: Admin) => {
    const res = await adminService.remove(row.id);
    if (res?.code === 200) {
      messageApi.success("管理员已删除");
      void load();
    } else if (res) {
      messageApi.error(res.msg || "删除失败");
    }
  };

  const columns: TableProps<Admin>["columns"] = [
    {
      title: "登录名",
      dataIndex: "userName",
      width: 180,
      render: (userName: string, row) => (
        <Space size={6}>
          <span className="mono">{userName}</span>
          {me?.id === row.id && <Tag color="blue">我</Tag>}
        </Space>
      ),
    },
    { title: "昵称", dataIndex: "nickName", width: 160, ellipsis: true, render: (v: string) => v || "—" },
    { title: "姓名", dataIndex: "realName", width: 160, ellipsis: true, render: (v: string) => v || "—" },
    {
      title: "启用",
      dataIndex: "status",
      width: 90,
      render: (status: number, row) => (
        <Switch
          size="small"
          checked={status === 1}
          disabled={me?.id === row.id}
          onChange={(checked) => void onToggle(row, checked)}
        />
      ),
    },
    {
      title: "待改密码",
      dataIndex: "mustChangePwd",
      width: 110,
      render: (must: boolean) => (must ? <Tag color="gold">待改密码</Tag> : ""),
    },
    {
      title: "上次登录",
      dataIndex: "lastLoginTime",
      width: 170,
      render: (t: string | null) => (t ? formatTime(t) : "从未登录"),
    },
    { title: "创建时间", dataIndex: "createTime", width: 170, render: (t: string) => formatTime(t) },
    {
      title: "操作",
      key: "actions",
      width: 150,
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button
            type="link"
            size="small"
            icon={<KeyOutlined />}
            onClick={() => {
              setResetting(row);
              resetForm.setFieldsValue({ password: "" });
            }}
          >
            重置密码
          </Button>
          {me?.id !== row.id && (
            <Popconfirm
              title={`删除管理员「${row.userName}」？`}
              description="对方的所有登录会立刻失效。"
              okText="删除"
              okButtonProps={{ danger: true }}
              cancelText="取消"
              onConfirm={() => void onDelete(row)}
            >
              <Button type="link" size="small" danger>
                删除
              </Button>
            </Popconfirm>
          )}
        </Space>
      ),
    },
  ];

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2>管理员</h2>
          <p>能登录这个控制台的人。管理员账号不能用来访问 S3 接口，程序请用「访问密钥」。</p>
        </div>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>
            新建管理员
          </Button>
        </Space>
      </div>
      <Card>
        <Table<Admin>
          rowKey="id"
          size="middle"
          loading={loading}
          dataSource={rows}
          columns={columns}
          pagination={false}
          scroll={{ x: 1000 }}
        />
      </Card>

      <Modal
        title="新建管理员"
        open={createOpen}
        onCancel={() => setCreateOpen(false)}
        onOk={() => createForm.submit()}
        okText="创建"
        cancelText="取消"
        confirmLoading={saving}
        destroyOnHidden
      >
        <Form form={createForm} layout="vertical" requiredMark={false} onFinish={(v) => void onCreate(v)} style={{ marginTop: 16 }}>
          <Form.Item
            label="登录名"
            name="userName"
            extra="3–32 位，小写字母、数字、点、下划线、短横线，以字母或数字开头。创建后不能改。"
            normalize={(v: string) => v.trim().toLowerCase()}
            rules={[
              { required: true, message: "请输入登录名" },
              { pattern: /^[a-z0-9][a-z0-9_.-]{2,31}$/, message: "登录名的写法不对" },
            ]}
          >
            <Input placeholder="例如 ops-zhang" autoFocus />
          </Form.Item>
          <Form.Item
            label="初始密码"
            name="password"
            extra="至少 8 位。对方首次登录时必须改掉。把密码通过安全的方式告诉对方。"
            rules={[
              { required: true, message: "请输入初始密码" },
              { min: 8, message: "密码至少 8 位" },
            ]}
          >
            <Input.Password
              addonAfter={
                <Tooltip title="生成一个随机密码">
                  <Button
                    size="small"
                    type="text"
                    icon={<SafetyCertificateOutlined />}
                    onClick={() => createForm.setFieldValue("password", randomPassword(16))}
                  />
                </Tooltip>
              }
            />
          </Form.Item>
          <Space size={16} style={{ display: "flex" }}>
            <Form.Item label="昵称" name="nickName" rules={[{ max: 32, message: "昵称最多 32 个字" }]} style={{ flex: 1 }}>
              <Input />
            </Form.Item>
            <Form.Item label="姓名" name="realName" rules={[{ max: 32, message: "姓名最多 32 个字" }]} style={{ flex: 1 }}>
              <Input />
            </Form.Item>
          </Space>
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            重置「<span className="mono">{resetting?.userName}</span>」的密码
          </span>
        }
        open={!!resetting}
        onCancel={() => setResetting(null)}
        onOk={() => resetForm.submit()}
        okText="重置"
        cancelText="取消"
        confirmLoading={saving}
        destroyOnHidden
      >
        <Typography.Paragraph type="secondary" style={{ marginTop: 16 }}>
          重置后对方的登录全部失效，下次登录要先改密码。
        </Typography.Paragraph>
        <Form form={resetForm} layout="vertical" requiredMark={false} onFinish={(v) => void onReset(v)}>
          <Form.Item
            label="新密码"
            name="password"
            rules={[
              { required: true, message: "请输入新密码" },
              { min: 8, message: "密码至少 8 位" },
            ]}
          >
            <Input.Password
              addonAfter={
                <Tooltip title="生成一个随机密码">
                  <Button
                    size="small"
                    type="text"
                    icon={<SafetyCertificateOutlined />}
                    onClick={() => resetForm.setFieldValue("password", randomPassword(16))}
                  />
                </Tooltip>
              }
            />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
};

export default Admins;
