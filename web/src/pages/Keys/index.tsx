import { Alert, Button, Card, Form, Input, Modal, Popconfirm, Select, Space, Switch, Table, Tag, Tooltip, Typography, message, type TableProps } from "antd";
import { CopyOutlined, KeyOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import bucketService from "@/api/service/bucketService";
import keyService from "@/api/service/keyService";
import GrantEditor from "@/components/GrantEditor";
import GrantTags from "@/components/GrantTags";
import { useAuthStore } from "@/stores";
import { useI18n } from "@/contexts/I18nContext";
import type { AccessKey, Grant } from "@/types";
import { copyText } from "@/utils";
import { maxPermWithin } from "@/utils/grants";
import { canCreateKey, effectiveGrants, isSuperAdmin } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

interface KeyForm {
  name: string;
  grants: Grant[];
  expiryKind: "never" | "days";
  expiresDays?: number;
}

// 新建密钥时的第一条授权：挑一个自己用得了的桶，权限取这个桶上的最高一级（普通用户最高到读写）
function blankGrant(buckets: string[], limits?: Grant[]): Grant {
  const bucket = buckets.find((b) => maxPermWithin(limits, b, "") !== null) ?? (maxPermWithin(limits, "*", "") ? "*" : buckets[0] ?? "*");
  const top = maxPermWithin(limits, bucket, "") ?? "readonly";
  return { bucket, prefix: "", perm: top === "admin" ? "readonly" : top };
}

const Keys: React.FC = () => {
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<AccessKey[]>([]);
  const [buckets, setBuckets] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<AccessKey | null>(null);
  // 刚创建出来的密钥：私钥只有这一次机会给人看
  const [created, setCreated] = useState<AccessKey | null>(null);
  const [form] = Form.useForm<KeyForm>();
  const me = useAuthStore((s) => s.user);
  const { t } = useI18n();
  // 普通用户签发的密钥不能超出自己的权限：给编辑器一份上限，选项就只在这份权限里
  const superUser = isSuperAdmin(me);
  const limits = superUser ? undefined : effectiveGrants(me);
  // 一条授权都没有的普通用户签出来的密钥什么都做不了（后端也会拒），不给他「新建」
  const canCreate = canCreateKey(me);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await keyService.list();
      if (res?.code === 200 && Array.isArray(res.data)) setRows(res.data);
      else if (res) messageApi.error(res.msg || t("读取密钥失败"));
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

  const openCreate = () => {
    setEditing(null);
    // 有上限时默认那一行取自己权限里最高的那一级，由编辑器的「添加一条授权」给出同样的默认值
    form.setFieldsValue({
      name: "",
      grants: [blankGrant(buckets, limits)],
      expiryKind: "never",
      expiresDays: 90,
    });
    setOpen(true);
  };

  const openEdit = (row: AccessKey) => {
    setEditing(row);
    const expiresAt = row.expiresAt ? new Date(row.expiresAt) : null;
    const stillValid = !!expiresAt && expiresAt.getTime() > Date.now();
    form.setFieldsValue({
      name: row.name,
      grants: row.grants?.length ? row.grants : [blankGrant(buckets, limits)],
      expiryKind: stillValid ? "days" : "never",
      // 已经过期的密钥，编辑时按「永久」显示；再填天数就是从现在算
      expiresDays: stillValid ? Math.max(1, Math.ceil((expiresAt!.getTime() - Date.now()) / 86400000)) : 90,
    });
    setOpen(true);
  };

  const onSubmit = async (values: KeyForm) => {
    const payload = {
      name: values.name.trim(),
      grants: values.grants ?? [],
      expiresAt:
        values.expiryKind === "days" && values.expiresDays
          ? new Date(Date.now() + values.expiresDays * 86400000).toISOString()
          : undefined,
    };
    setSaving(true);
    try {
      const res = editing
        ? await keyService.update(editing.accessKey, payload)
        : await keyService.create(payload);
      if (res?.code === 200) {
        setOpen(false);
        if (editing) {
          messageApi.success(t("密钥已更新"));
        } else if (res.data) {
          setCreated(res.data);
        }
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("保存失败"));
      }
    } finally {
      setSaving(false);
    }
  };

  const onToggle = async (row: AccessKey, enabled: boolean) => {
    const res = await keyService.update(row.accessKey, { enabled });
    if (res?.code === 200) void load();
    else messageApi.error(res?.msg || t("修改失败"));
  };

  const onDelete = async (row: AccessKey) => {
    const res = await keyService.remove(row.accessKey);
    if (res?.code === 200) {
      messageApi.success(t("密钥已删除"));
      void load();
    } else if (res) {
      messageApi.error(res.msg || t("删除失败"));
    }
  };

  const columns: TableProps<AccessKey>["columns"] = [
    {
      title: t("common.name"),
      dataIndex: "name",
      width: 180,
      ellipsis: true,
      render: (name: string) => name || <span style={{ color: "var(--tl-text-faint)" }}>{t("未命名")}</span>,
    },
    {
      title: "AccessKey",
      dataIndex: "accessKey",
      width: 230,
      render: (accessKey: string) => (
        <Space size={6}>
          <span className="mono">{accessKey}</span>
          <Tooltip title={t("复制")}>
            <Button
              size="small"
              type="text"
              icon={<CopyOutlined />}
              onClick={() => void copyText(accessKey)}
            />
          </Tooltip>
        </Space>
      ),
    },
    {
      title: t("权限"),
      dataIndex: "grants",
      width: 120,
      ellipsis: true,
      render: (grants: Grant[]) => <GrantTags grants={grants} />,
    },
    ...(superUser
      ? [
          {
            title: t("属主"),
            dataIndex: "createdBy" as const,
            width: 140,
            ellipsis: true,
            render: (v: string) => v || "—",
          },
        ]
      : []),
    {
      title: t("common.enabled"),
      dataIndex: "enabled",
      width: 80,
      render: (enabled: boolean, row) => (
        <Switch size="small" checked={enabled} onChange={(checked) => void onToggle(row, checked)} />
      ),
    },
    {
      title: t("有效期"),
      dataIndex: "expiresAt",
      width: 180,
      render: (expiresAt: string | null) => {
        if (!expiresAt) return <Tag>{t("永不过期")}</Tag>;
        const expired = new Date(expiresAt).getTime() <= Date.now();
        return (
          <Tooltip title={t("到 {p1}", { p1: formatTime(expiresAt) })}>
            <Tag color={expired ? "red" : "gold"}>{expired ? t("已过期 · {p1}", { p1: formatTime(expiresAt) }) : formatTime(expiresAt)}</Tag>
          </Tooltip>
        );
      },
    },
    {
      title: t("最近使用"),
      dataIndex: "lastUsedTime",
      width: 170,
      render: (v: string | null) => (v ? formatTime(v) : t("从未")),
    },
    {
      title: t("common.actions"),
      key: "actions",
      width: 140,
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button type="link" size="small" onClick={() => openEdit(row)}>
            {t("common.edit")}</Button>
          <Popconfirm
            title={t("确认删除该访问密钥？")}
            description={t("删除后该密钥将立即失效")}
            okText={t("common.delete")}
            okButtonProps={{ danger: true }}
            cancelText={t("common.cancel")}
            onConfirm={() => void onDelete(row)}
          >
            <Button type="link" size="small" danger>
              {t("common.delete")}</Button>
          </Popconfirm>
        </Space>
      ),
    },
  ];

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2>{t("keys.title")}</h2>
          {superUser ? (
            <p>{t("keys.subtitleAdmin")}</p>
          ) : (
            <p>{t("keys.subtitleUser")}</p>
          )}
        </div>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}</Button>
          {canCreate && (
            <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
              {t("keys.new")}</Button>
          )}
        </Space>
      </div>
      {!canCreate && (
        <Alert type="info" showIcon message={t("你还没有任何存储桶权限，先找管理员给你授权，再创建密钥")} style={{ marginBottom: 16 }} />
      )}
      <Card>
        <Table<AccessKey>
          rowKey="accessKey"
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
          scroll={{ x: superUser ? 1150 : 1000 }}
          locale={{ emptyText: t("暂无访问密钥") }}
        />
      </Card>

      <Modal
        title={editing ? t("编辑密钥") : t("keys.new")}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        width={680}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" requiredMark={false} onFinish={(v) => void onSubmit(v)} style={{ marginTop: 16 }}>
          <Form.Item
            label={t("common.name")}
            name="name"
            extra={t("用于标识调用方，例如 media-service、backup-job")}
            rules={[{ max: 64, message: t("名称最多 64 个字") }]}
          >
            <Input placeholder={t("用途说明")} />
          </Form.Item>
          <Form.Item label={t("权限")} required style={{ marginBottom: 8 }}>
            <GrantEditor buckets={buckets} allowAdmin={superUser} limits={limits} />
          </Form.Item>
          <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginTop: -8 }}>
            {t("只读：能列出和下载；读写：还能上传、删除")}
            {superUser && t("；管理：全部存储桶的全部权限，包括建桶和删桶")}
            {!superUser && (
              <>
                <br />
                {t("一条授权都没有的密钥什么都做不了")}
              </>
            )}
          </Typography.Paragraph>
          <Space size={16} align="start">
            <Form.Item label={t("有效期")} name="expiryKind">
              <Select
                style={{ width: 160 }}
                options={[
                  { value: "never", label: t("永不过期") },
                  { value: "days", label: t("按天数计") },
                ]}
              />
            </Form.Item>
            <Form.Item noStyle shouldUpdate={(prev: KeyForm, cur: KeyForm) => prev.expiryKind !== cur.expiryKind}>
              {({ getFieldValue }) =>
                getFieldValue("expiryKind") === "days" ? (
                  <Form.Item
                    label={t("从现在起")}
                    name="expiresDays"
                    rules={[{ required: true, message: t("填天数") }]}
                  >
                    <Input type="number" min={1} max={3650} suffix={t("天后过期")} style={{ width: 160 }} />
                  </Form.Item>
                ) : null
              }
            </Form.Item>
          </Space>
        </Form>
      </Modal>

      <Modal
        open={!!created}
        title={
          <span>
            <KeyOutlined /> {t("密钥已创建")}</span>
        }
        onCancel={() => setCreated(null)}
        footer={
          <Button type="primary" onClick={() => setCreated(null)}>
            {t("我已经保存好了")}</Button>
        }
        width={560}
      >
        <Typography.Paragraph type="warning">
          {t("私钥（SecretKey）只显示这一次，关掉这个窗口就再也看不到了；现在就复制到程序的配置里")}</Typography.Paragraph>
        {created && (
          <div className="secret-box">
            <div className="secret-row">
              <span className="secret-label">AccessKey</span>
              <span className="mono">{created.accessKey}</span>
              <Button
                size="small"
                icon={<CopyOutlined />}
                onClick={() => void copyText(created.accessKey)}
              >
                {t("复制")}</Button>
            </div>
            <div className="secret-row">
              <span className="secret-label">SecretKey</span>
              <span className="mono">{created.secretKey}</span>
              <Button
                size="small"
                icon={<CopyOutlined />}
                onClick={() => void copyText(created.secretKey || "")}
              >
                {t("复制")}</Button>
            </div>
          </div>
        )}
      </Modal>
    </div>
  );
};

export default Keys;
