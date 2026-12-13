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
import { useI18n } from "@/contexts/I18nContext";
import type { Admin, Grant, Role } from "@/types";
import { randomPassword } from "@/utils";
import { roleLabel } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface CreateForm {
  userName: string;
  password: string;
  role: Role;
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
  const { t } = useI18n();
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
      else if (res) messageApi.error(res.msg || t("读取用户失败"));
    } finally {
      setLoading(false);
    }
  }, [messageApi, t]);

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
        role: values.role,
        grants: values.role === "user" ? values.grants ?? [] : [],
      });
      if (res?.code === 200) {
        messageApi.success(t("用户已创建，对方首次登录时要改密码"));
        setCreateOpen(false);
        createForm.resetFields();
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("创建失败"));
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
        messageApi.success(t("已保存"));
        setEditing(null);
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("保存失败"));
      }
    } finally {
      setSaving(false);
    }
  };

  const onToggle = async (row: Admin, enabled: boolean) => {
    const res = await userService.update(row.id, { status: enabled ? 1 : 0 });
    if (res?.code === 200) void load();
    else messageApi.error(res?.msg || t("修改失败"));
  };

  const onReset = async (values: { password: string }) => {
    if (!resetting) return;
    setSaving(true);
    try {
      const res = await userService.resetPassword(resetting.id, values.password);
      if (res?.code === 200) {
        messageApi.success(t("密码已重置，对方下次登录时要改密码"));
        setResetting(null);
        resetForm.resetFields();
      } else if (res) {
        messageApi.error(res.msg || t("重置失败"));
      }
    } finally {
      setSaving(false);
    }
  };

  const onDelete = async (row: Admin) => {
    const res = await userService.remove(row.id);
    if (res?.code === 200) {
      messageApi.success(t("用户已删除"));
      void load();
    } else if (res) {
      messageApi.error(res.msg || t("删除失败"));
    }
  };

  const roleTag = (role?: string) => {
    const key = !role || role === "super_admin" ? "super_admin" : "user";
    return <Tag color={ROLE_COLOR[key]}>{roleLabel(key)}</Tag>;
  };

  const columns: TableProps<Admin>["columns"] = [
    {
      title: t("登录名"),
      dataIndex: "userName",
      width: 170,
      render: (userName: string, row) => (
        <Space size={6}>
          <span className="mono">{userName}</span>
          {me?.id === row.id && <Tag color="blue">{t("我")}</Tag>}
        </Space>
      ),
    },
    { title: t("角色"), dataIndex: "role", width: 100, render: (role?: string) => roleTag(role) },
    {
      title: t("用户组"),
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
      title: t("直接授权"),
      dataIndex: "grants",
      width: 320,
      render: (grants: Grant[] | undefined, row) =>
        !row.role || row.role === "super_admin" ? t("overview.allBuckets") : <GrantTags grants={grants} />,
    },
    {
      title: t("common.enabled"),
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
      title: t("待改密码"),
      dataIndex: "mustChangePwd",
      width: 100,
      render: (must: boolean) => (must ? <Tag color="gold">{t("待改密码")}</Tag> : ""),
    },
    {
      title: t("上次登录"),
      dataIndex: "lastLoginTime",
      width: 160,
      render: (v: string | null) => (v ? formatTime(v) : t("从未登录")),
    },
    {
      title: t("common.actions"),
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
            {t("角色与授权")}</Button>
          <Button
            type="link"
            size="small"
            icon={<KeyOutlined />}
            onClick={() => {
              setResetting(row);
              resetForm.setFieldsValue({ password: "" });
            }}
          >
            {t("重置密码")}</Button>
          {me?.id !== row.id && (
            <Popconfirm
              title={t("确认删除用户「{p1}」？", { p1: row.userName })}
              description={t("删除后该用户的所有会话将立即失效，名下访问密钥将一并删除。")}
              okText={t("common.delete")}
              okButtonProps={{ danger: true }}
              cancelText={t("common.cancel")}
              onConfirm={() => void onDelete(row)}
            >
              <Button type="link" size="small" danger>
                {t("common.delete")}</Button>
            </Popconfirm>
          )}
        </Space>
      ),
    },
  ];

  const grantEditor = (
    <>
      <Form.Item label={t("直接授权")} style={{ marginBottom: 8 }}>
        <GrantEditor buckets={buckets} allowAdmin={false} emptyText={t("没有直接授权。也可以之后把他加进用户组，权限取两边的并集。")} />
      </Form.Item>
      <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginTop: -8 }}>
        {t("只读：能在控制台里看到、下载。读写：还能上传、删除、新建文件夹。按前缀授权可以只放开桶里的某一段，比如")}{" "}
        <span className="mono">photos/public/</span>
        {t("。")}
      </Typography.Paragraph>
    </>
  );

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2>{t("users.title")}</h2>
          <p>{t("users.subtitle")}</p>
        </div>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}</Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setCreateOpen(true)}>
            {t("users.new")}</Button>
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
            showTotal: (total) => t("共 {total} 条", { total: total }),
          }}
          scroll={{ x: 1500 }}
        />
      </Card>

      <Modal
        title={t("users.new")}
        open={createOpen}
        onCancel={() => setCreateOpen(false)}
        onOk={() => createForm.submit()}
        okText={t("创建")}
        cancelText={t("common.cancel")}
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
          <Form.Item label={t("角色")} name="role">
            <Radio.Group
              options={[
                { value: "user", label: t("普通用户") },
                { value: "super_admin", label: t("超级管理员") },
              ]}
            />
          </Form.Item>
          <Form.Item
            label={t("登录名")}
            name="userName"
            extra={t("3–32 位小写字母、数字、点、下划线或短横线，以字母或数字开头，创建后不可修改。")}
            normalize={(v: string) => v.trim().toLowerCase()}
            rules={[
              { required: true, message: t("请输入登录名") },
              { pattern: /^[a-z0-9][a-z0-9_.-]{2,31}$/, message: t("登录名的写法不对") },
            ]}
          >
            <Input placeholder={t("例如 ops-zhang")} autoFocus />
          </Form.Item>
          <Form.Item
            label={t("初始密码")}
            name="password"
            extra={t("至少 8 位字符，首次登录须修改密码。")}
            rules={[
              { required: true, message: t("请输入初始密码") },
              { min: 8, message: t("密码至少 8 位") },
            ]}
          >
            <Input.Password
              addonAfter={
                <Tooltip title={t("生成一个随机密码")}>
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
          {createRole === "user" && grantEditor}
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            <span className="mono">{editing?.userName}</span> {t("的角色与授权")}</span>
        }
        open={!!editing}
        onCancel={() => setEditing(null)}
        onOk={() => editForm.submit()}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        width={720}
        destroyOnHidden
      >
        <Form form={editForm} layout="vertical" requiredMark={false} onFinish={(v) => void onEdit(v)} style={{ marginTop: 16 }}>
          <Form.Item
            label={t("角色")}
            name="role"
            extra={me?.id === editing?.id ? t("不能修改自己的角色。") : undefined}
          >
            <Radio.Group
              disabled={me?.id === editing?.id}
              options={[
                { value: "user", label: t("普通用户") },
                { value: "super_admin", label: t("超级管理员") },
              ]}
            />
          </Form.Item>
          {editRole === "user" && grantEditor}
          <Typography.Paragraph type="secondary" style={{ fontSize: 12 }}>
            {t("收紧授权以后，这个用户名下超出范围的访问密钥会被自动停用；超级管理员的角色不受授权限制。")}</Typography.Paragraph>
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            {t("重置「")}<span className="mono">{resetting?.userName}</span>{t("」的密码")}</span>
        }
        open={!!resetting}
        onCancel={() => setResetting(null)}
        onOk={() => resetForm.submit()}
        okText={t("重置")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        destroyOnHidden
      >
        <Typography.Paragraph type="secondary" style={{ marginTop: 16 }}>
          {t("重置后对方的登录全部失效，下次登录要先改密码。")}</Typography.Paragraph>
        <Form form={resetForm} layout="vertical" requiredMark={false} onFinish={(v) => void onReset(v)}>
          <Form.Item
            label={t("新密码")}
            name="password"
            rules={[
              { required: true, message: t("请输入新密码") },
              { min: 8, message: t("密码至少 8 位") },
            ]}
          >
            <Input.Password
              addonAfter={
                <Tooltip title={t("生成一个随机密码")}>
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
