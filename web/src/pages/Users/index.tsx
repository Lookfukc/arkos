import {
  Button,
  Card,
  Form,
  Input,
  Modal,
  Popconfirm,
  Radio,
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
import userService from "@/api/service/userService";
import bucketService from "@/api/service/bucketService";
import GrantEditor from "@/components/GrantEditor";
import GrantTags from "@/components/GrantTags";
import { useAuthStore } from "@/stores";
import type { Admin, Grant, Role } from "@/types";
import { randomPassword } from "@/utils";
import { ROLE_LABEL } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface CreateForm {
  userName: string;
  password: string;
  role: Role;
  nickName: string;
  realName: string;
  grants: Grant[];
}

interface EditForm {
  role: Role;
  grants: Grant[];
}

const ROLE_COLOR: Record<Role, string> = { super_admin: "gold", user: "blue" };

const Users: React.FC = () => {
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<Admin[]>([]);
  const [buckets, setBuckets] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [editing, setEditing] = useState<Admin | null>(null);
  const [resetting, setResetting] = useState<Admin | null>(null);
  const me = useAuthStore((s) => s.user);
  const [createForm] = Form.useForm<CreateForm>();
  const [editForm] = Form.useForm<EditForm>();
  const [resetForm] = Form.useForm<{ password: string }>();
  const createRole = Form.useWatch("role", createForm) ?? "user";
  const editRole = Form.useWatch("role", editForm) ?? editing?.role ?? "user";

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await userService.list();
      if (res?.code === 200 && Array.isArray(res.data)) setRows(res.data);
      else if (res) messageApi.error(res.msg || "读取用户失败");
    } finally {
      setLoading(false);
    }
  }, [messageApi]);

  useEffect(() => {
    void load();
    bucketService.list().then((res) => {
      if (res?.code === 200 && Array.isArray(res.data)) setBuckets(res.data.map((b) => b.name));
    });
  }, [load]);

  const onCreate = async (values: CreateForm) => {
    setSaving(true);
    try {
      const res = await userService.create({
        userName: values.userName.trim().toLowerCase(),
        password: values.password,
        nickName: values.nickName?.trim() || "",
        realName: values.realName?.trim() || "",
        role: values.role,
        grants: values.role === "user" ? values.grants ?? [] : [],
      });
      if (res?.code === 200) {
        messageApi.success("用户已创建，对方首次登录时要改密码");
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

  const onEdit = async (values: EditForm) => {
    if (!editing) return;
    setSaving(true);
    try {
      const res = await userService.update(editing.id, {
        role: values.role,
        grants: values.role === "user" ? values.grants ?? [] : [],
      });
      if (res?.code === 200) {
        messageApi.success("已保存");
        setEditing(null);
        void load();
      } else if (res) {
        messageApi.error(res.msg || "保存失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onToggle = async (row: Admin, enabled: boolean) => {
    const res = await userService.update(row.id, { status: enabled ? 1 : 0 });
    if (res?.code === 200) void load();
    else messageApi.error(res?.msg || "修改失败");
  };

  const onReset = async (values: { password: string }) => {
    if (!resetting) return;
    setSaving(true);
    try {
      const res = await userService.resetPassword(resetting.id, values.password);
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
    const res = await userService.remove(row.id);
    if (res?.code === 200) {
      messageApi.success("用户已删除");
      void load();
    } else if (res) {
      messageApi.error(res.msg || "删除失败");
    }
  };

  const roleTag = (role?: string) => {
    const key = !role || role === "super_admin" ? "super_admin" : "user";
    return <Tag color={ROLE_COLOR[key]}>{ROLE_LABEL[key]}</Tag>;
  };

  const columns: TableProps<Admin>["columns"] = [
    {
      title: "登录名",
      dataIndex: "userName",
      width: 170,
      render: (userName: string, row) => (
        <Space size={6}>
          <span className="mono">{userName}</span>
          {me?.id === row.id && <Tag color="blue">我</Tag>}
        </Space>
      ),
    },
    { title: "角色", dataIndex: "role", width: 100, render: (role?: string) => roleTag(role) },
    { title: "昵称", dataIndex: "nickName", width: 130, ellipsis: true, render: (v: string) => v || "—" },
    { title: "姓名", dataIndex: "realName", width: 130, ellipsis: true, render: (v: string) => v || "—" },
    {
      title: "用户组",
      dataIndex: "groupNames",
      width: 150,
      render: (names: string[] | undefined, row) =>
        !row.role || row.role === "super_admin" ? (
          "—"
        ) : names?.length ? (
          <Space size={[4, 4]} wrap>
            {names.map((n) => (
              <Tag key={n} style={{ marginInlineEnd: 0 }}>
                {n}
              </Tag>
            ))}
          </Space>
        ) : (
          "—"
        ),
    },
    {
      title: "直接授权",
      dataIndex: "grants",
      width: 320,
      render: (grants: Grant[] | undefined, row) =>
        !row.role || row.role === "super_admin" ? "全部存储桶" : <GrantTags grants={grants} />,
    },
    {
      title: "启用",
      dataIndex: "status",
      width: 80,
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
      width: 100,
      render: (must: boolean) => (must ? <Tag color="gold">待改密码</Tag> : ""),
    },
    {
      title: "上次登录",
      dataIndex: "lastLoginTime",
      width: 160,
      render: (t: string | null) => (t ? formatTime(t) : "从未登录"),
    },
    {
      title: "操作",
      key: "actions",
      width: 220,
      fixed: "right",
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button
            type="link"
            size="small"
            onClick={() => {
              setEditing(row);
              editForm.setFieldsValue({
                role: row.role || "super_admin",
                grants: row.grants?.length ? row.grants : [],
              });
            }}
          >
            角色与授权
          </Button>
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
              title={`删除用户「${row.userName}」？`}
              description="对方的所有登录会立刻失效，名下的访问密钥会一并删除。"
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

  const grantEditor = (
    <>
      <Form.Item label="直接授权" style={{ marginBottom: 8 }}>
        <GrantEditor buckets={buckets} allowAdmin={false} emptyText="没有直接授权。也可以之后把他加进用户组，权限取两边的并集。" />
      </Form.Item>
      <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginTop: -8 }}>
        只读：能在控制台里看到、下载。读写：还能上传、删除、新建文件夹。按前缀授权可以只放开桶里的某一段，比如{" "}
        <span className="mono">photos/public/</span>。
      </Typography.Paragraph>
    </>
  );

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2>用户管理</h2>
          <p>能登录控制台的人。超级管理员什么都能做；普通用户只能看到被授权的存储桶。程序访问 S3 接口请用「访问密钥」。</p>
        </div>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>
            新建用户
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
          pagination={{
            defaultPageSize: 10,
            showSizeChanger: true,
            pageSizeOptions: [10, 20, 50, 100],
            showTotal: (t) => `共 ${t} 条`,
          }}
          scroll={{ x: 1500 }}
        />
      </Card>

      <Modal
        title="新建用户"
        open={createOpen}
        onCancel={() => setCreateOpen(false)}
        onOk={() => createForm.submit()}
        okText="创建"
        cancelText="取消"
        confirmLoading={saving}
        width={720}
        destroyOnHidden
      >
        <Form
          form={createForm}
          layout="vertical"
          requiredMark={false}
          initialValues={{ role: "user", grants: [] }}
          onFinish={(v) => void onCreate(v)}
          style={{ marginTop: 16 }}
        >
          <Form.Item label="角色" name="role">
            <Radio.Group
              options={[
                { value: "user", label: "普通用户" },
                { value: "super_admin", label: "超级管理员" },
              ]}
            />
          </Form.Item>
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
          {createRole === "user" && grantEditor}
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            <span className="mono">{editing?.userName}</span> 的角色与授权
          </span>
        }
        open={!!editing}
        onCancel={() => setEditing(null)}
        onOk={() => editForm.submit()}
        okText="保存"
        cancelText="取消"
        confirmLoading={saving}
        width={720}
        destroyOnHidden
      >
        <Form form={editForm} layout="vertical" requiredMark={false} onFinish={(v) => void onEdit(v)} style={{ marginTop: 16 }}>
          <Form.Item
            label="角色"
            name="role"
            extra={me?.id === editing?.id ? "不能修改自己的角色。" : undefined}
          >
            <Radio.Group
              disabled={me?.id === editing?.id}
              options={[
                { value: "user", label: "普通用户" },
                { value: "super_admin", label: "超级管理员" },
              ]}
            />
          </Form.Item>
          {editRole === "user" && grantEditor}
          <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
            收紧授权以后，这个用户名下超出范围的访问密钥会被自动停用；超级管理员的角色不受授权限制。
          </Typography.Paragraph>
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

export default Users;
