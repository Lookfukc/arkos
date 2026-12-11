import {
  Button,
  Card,
  Form,
  Input,
  Modal,
  Popconfirm,
  Select,
  Space,
  Switch,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
  type TableProps,
} from "antd";
import { CopyOutlined, KeyOutlined, MinusCircleOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import bucketService from "@/api/service/bucketService";
import keyService from "@/api/service/keyService";
import type { AccessKey, Grant, Perm } from "@/types";
import { copyText } from "@/utils";
import { formatTime } from "@/utils/time";
import "../console.scss";

const PERM_OPTIONS: { value: Perm; label: string }[] = [
  { value: "readonly", label: "只读", },
  { value: "readwrite", label: "读写", },
  { value: "admin", label: "管理", },
];

const PERM_COLOR: Record<string, string> = {
  readonly: "green",
  readwrite: "blue",
  admin: "purple",
};

// 每条授权一行的编辑器。选「管理」就是全部桶的全部权限，桶和前缀不让再填
function GrantRow({
  index,
  buckets,
  onRemove,
}: {
  index: number;
  buckets: string[];
  onRemove: () => void;
}) {
  const form = Form.useFormInstance<KeyForm>();
  const perm = Form.useWatch(["grants", index, "perm"], form);

  return (
    <Space align="baseline" wrap>
      <Form.Item
        name={[index, "bucket"]}
        rules={[{ required: true, message: "选一个桶" }]}
        style={{ marginBottom: 8 }}
      >
        <Select
          style={{ width: 180 }}
          disabled={perm === "admin"}
          options={[{ value: "*", label: "全部存储桶" }, ...buckets.map((b) => ({ value: b }))]}
        />
      </Form.Item>
      <Form.Item name={[index, "prefix"]} style={{ marginBottom: 8 }}>
        <Input style={{ width: 200 }} placeholder="前缀，留空 = 整个桶" disabled={perm === "admin"} />
      </Form.Item>
      <Form.Item name={[index, "perm"]} rules={[{ required: true }]} style={{ marginBottom: 8 }}>
        <Select
          style={{ width: 100 }}
          options={PERM_OPTIONS}
          onChange={(value: Perm) => {
            if (value !== "admin") return;
            form.setFields([
              { name: ["grants", index, "bucket"], value: "*" },
              { name: ["grants", index, "prefix"], value: "" },
            ]);
          }}
        />
      </Form.Item>
      <Button type="text" danger icon={<MinusCircleOutlined />} onClick={onRemove} />
    </Space>
  );
}

interface KeyForm {
  name: string;
  grants: Grant[];
  expiryKind: "never" | "days";
  expiresDays?: number;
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

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await keyService.list();
      if (res?.code === 200 && Array.isArray(res.data)) setRows(res.data);
      else if (res) messageApi.error(res.msg || "读取密钥失败");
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

  const openCreate = () => {
    setEditing(null);
    form.setFieldsValue({
      name: "",
      grants: [{ bucket: buckets[0] ?? "*", prefix: "", perm: "readonly" }],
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
      grants: row.grants?.length ? row.grants : [{ bucket: "*", prefix: "", perm: "readonly" }],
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
          messageApi.success("密钥已更新");
        } else if (res.data) {
          setCreated(res.data);
        }
        void load();
      } else if (res) {
        messageApi.error(res.msg || "保存失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onToggle = async (row: AccessKey, enabled: boolean) => {
    const res = await keyService.update(row.accessKey, { enabled });
    if (res?.code === 200) void load();
    else messageApi.error(res?.msg || "修改失败");
  };

  const onDelete = async (row: AccessKey) => {
    const res = await keyService.remove(row.accessKey);
    if (res?.code === 200) {
      messageApi.success("密钥已删除");
      void load();
    } else if (res) {
      messageApi.error(res.msg || "删除失败");
    }
  };

  const columns: TableProps<AccessKey>["columns"] = [
    {
      title: "名称",
      dataIndex: "name",
      width: 180,
      ellipsis: true,
      render: (name: string) => name || <span style={{ color: "var(--tl-text-faint)" }}>未命名</span>,
    },
    {
      title: "AccessKey",
      dataIndex: "accessKey",
      width: 230,
      render: (accessKey: string) => (
        <Space size={6}>
          <span className="mono">{accessKey}</span>
          <Tooltip title="复制">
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
      title: "权限",
      dataIndex: "grants",
      render: (grants: Grant[]) => (
        <Space size={[4, 4]} wrap>
          {(grants ?? []).map((g, i) => (
            <Tag key={i} color={PERM_COLOR[g.perm] || "default"}>
              {g.perm === "admin" || g.bucket === "*" ? "全部存储桶" : g.bucket}
              {g.prefix ? ` / ${g.prefix}` : ""} · {PERM_OPTIONS.find((p) => p.value === g.perm)?.label ?? g.perm}
            </Tag>
          ))}
        </Space>
      ),
    },
    {
      title: "启用",
      dataIndex: "enabled",
      width: 80,
      render: (enabled: boolean, row) => (
        <Switch size="small" checked={enabled} onChange={(checked) => void onToggle(row, checked)} />
      ),
    },
    {
      title: "有效期",
      dataIndex: "expiresAt",
      width: 180,
      render: (expiresAt: string | null) => {
        if (!expiresAt) return <Tag>永不过期</Tag>;
        const expired = new Date(expiresAt).getTime() <= Date.now();
        return (
          <Tooltip title={`到 ${formatTime(expiresAt)}`}>
            <Tag color={expired ? "red" : "gold"}>{expired ? `已过期 · ${formatTime(expiresAt)}` : formatTime(expiresAt)}</Tag>
          </Tooltip>
        );
      },
    },
    {
      title: "最近使用",
      dataIndex: "lastUsedTime",
      width: 170,
      render: (t: string | null) => (t ? formatTime(t) : "从未"),
    },
    {
      title: "操作",
      key: "actions",
      width: 140,
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button type="link" size="small" onClick={() => openEdit(row)}>
            编辑
          </Button>
          <Popconfirm
            title="删除这把密钥？"
            description="用它访问的程序会立刻失败。"
            okText="删除"
            okButtonProps={{ danger: true }}
            cancelText="取消"
            onConfirm={() => void onDelete(row)}
          >
            <Button type="link" size="small" danger>
              删除
            </Button>
          </Popconfirm>
        </Space>
      ),
    },
  ];

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <h2>访问密钥</h2>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
            新建密钥
          </Button>
        </Space>
      </div>
      <Card>
        <Table<AccessKey>
          rowKey="accessKey"
          size="middle"
          loading={loading}
          dataSource={rows}
          columns={columns}
          pagination={false}
          scroll={{ x: 1000 }}
          locale={{ emptyText: "还没有访问密钥。程序（S3 客户端、SDK）靠它来读写存储桶" }}
        />
      </Card>

      <Modal
        title={editing ? "编辑密钥" : "新建密钥"}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText="保存"
        cancelText="取消"
        confirmLoading={saving}
        width={680}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" requiredMark={false} onFinish={(v) => void onSubmit(v)} style={{ marginTop: 16 }}>
          <Form.Item
            label="名称"
            name="name"
            extra="写清楚是哪个程序在用，比如「相册后端」「备份脚本」。"
            rules={[{ max: 64, message: "名称最多 64 个字" }]}
          >
            <Input placeholder="用途说明" />
          </Form.Item>
          <Form.Item label="权限" required>
            <Form.List name="grants">
              {(fields, { add, remove }) => (
                <>
                  {fields.map((f) => (
                    <GrantRow key={f.key} index={f.name} buckets={buckets} onRemove={() => remove(f.name)} />
                  ))}
                  <Button
                    type="dashed"
                    icon={<PlusOutlined />}
                    onClick={() => add({ bucket: buckets[0] ?? "*", prefix: "", perm: "readonly" })}
                    disabled={!buckets.length}
                  >
                    添加一条授权
                  </Button>
                </>
              )}
            </Form.List>
          </Form.Item>
          <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginTop: -8 }}>
            只读：能列出和下载。读写：还能上传、删除。管理：全部存储桶的全部权限，包括建桶和删桶。
          </Typography.Paragraph>
          <Space size={16} align="start">
            <Form.Item label="有效期" name="expiryKind">
              <Select
                style={{ width: 160 }}
                options={[
                  { value: "never", label: "永不过期" },
                  { value: "days", label: "按天数计" },
                ]}
              />
            </Form.Item>
            <Form.Item noStyle shouldUpdate={(prev: KeyForm, cur: KeyForm) => prev.expiryKind !== cur.expiryKind}>
              {({ getFieldValue }) =>
                getFieldValue("expiryKind") === "days" ? (
                  <Form.Item
                    label="从现在起"
                    name="expiresDays"
                    rules={[{ required: true, message: "填天数" }]}
                  >
                    <Input type="number" min={1} max={3650} suffix="天后过期" style={{ width: 160 }} />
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
            <KeyOutlined /> 密钥已创建
          </span>
        }
        onCancel={() => setCreated(null)}
        footer={
          <Button type="primary" onClick={() => setCreated(null)}>
            我已经保存好了
          </Button>
        }
        width={560}
      >
        <Typography.Paragraph type="warning">
          私钥（SecretKey）只显示这一次，关掉这个窗口就再也看不到了。现在就复制到程序的配置里。
        </Typography.Paragraph>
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
                复制
              </Button>
            </div>
            <div className="secret-row">
              <span className="secret-label">SecretKey</span>
              <span className="mono">{created.secretKey}</span>
              <Button
                size="small"
                icon={<CopyOutlined />}
                onClick={() => void copyText(created.secretKey || "")}
              >
                复制
              </Button>
            </div>
          </div>
        )}
      </Modal>
    </div>
  );
};

export default Keys;
