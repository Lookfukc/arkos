import { Button, Card, Form, Input, InputNumber, Modal, Popconfirm, Radio, Select, Space, Switch, Table, Tag, message, type TableProps } from "antd";
import { FolderOpenOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import bucketService from "@/api/service/bucketService";
import { useAuthStore } from "@/stores";
import { useI18n } from "@/contexts/I18nContext";
import type { Bucket } from "@/types";
import { formatSize } from "@/utils/formatSize";
import { canWriteBucket, isSuperAdmin } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";

// 和 S3 的命名规则一致：小写字母、数字、点、短横线，3–63 位，头尾是字母或数字
const NAME_RULE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
const LOOKS_LIKE_IP = /^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$/;

function nameError(name: string): string | null {
  if (!NAME_RULE.test(name)) return "只能用小写字母、数字、点和短横线，3–63 位，头尾是字母或数字";
  if (name.includes("..") || name.includes(".-") || name.includes("-.")) return "不能有连续的点，点旁边不能挨着短横线";
  if (name.includes("-") && /^\d{1,3}-\d{1,3}-\d{1,3}-\d{1,3}$/.test(name)) return "不能长得像 IP 地址";
  if (LOOKS_LIKE_IP.test(name)) return "不能是 IP 地址";
  return null;
}

// 容量配额的单位换算。按 1024 进，和列表里显示文件大小用的是同一套
const UNIT: Record<string, number> = { MB: 1024 ** 2, GB: 1024 ** 3, TB: 1024 ** 4 };
const UNIT_OPTIONS = Object.keys(UNIT).map((u) => ({ value: u, label: u }));

/** 把字节数拆成「数字 + 单位」，优先用整数写得下的最大单位 */
function splitBytes(bytes: number): { value: number; unit: string } {
  for (const unit of ["TB", "GB"]) {
    if (bytes >= UNIT[unit] && bytes % UNIT[unit] === 0) return { value: bytes / UNIT[unit], unit };
  }
  return { value: Math.round((bytes / UNIT.MB) * 100) / 100, unit: "MB" };
}

interface QuotaForm {
  kind: "none" | "limit";
  value?: number;
  unit: string;
}

const toBytes = (f: QuotaForm): number => (f.kind === "none" || !f.value ? 0 : Math.round(f.value * UNIT[f.unit]));

const Buckets: React.FC = () => {
  const navigate = useNavigate();
  const [messageApi, contextHolder] = message.useMessage();
  const me = useAuthStore((s) => s.user);
  const { t } = useI18n();
  const superUser = isSuperAdmin(me);
  const [rows, setRows] = useState<Bucket[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [open, setOpen] = useState(false);
  const [quotaTarget, setQuotaTarget] = useState<Bucket | null>(null);
  const [form] = Form.useForm<{ name: string } & QuotaForm>();
  const [quotaForm] = Form.useForm<QuotaForm>();

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await bucketService.list();
      if (res?.code === 200 && Array.isArray(res.data)) {
        setRows(res.data);
      } else if (res) {
        messageApi.error(res.msg || "读取存储桶失败");
      }
    } finally {
      setLoading(false);
    }
  }, [messageApi]);

  useEffect(() => {
    void load();
  }, [load]);

  const onCreate = async (values: { name: string } & QuotaForm) => {
    setSaving(true);
    try {
      const res = await bucketService.create(values.name, toBytes(values));
      if (res?.code === 200) {
        messageApi.success(`存储桶「${values.name}」已创建`);
        setOpen(false);
        form.resetFields();
        void load();
      } else if (res) {
        messageApi.error(res.msg || "创建失败");
      }
    } finally {
      setSaving(false);
    }
  };

  const onTogglePublic = async (row: Bucket, publicRead: boolean) => {
    const res = await bucketService.update(row.name, { publicRead });
    if (res?.code === 200) {
      void load();
    } else if (res) {
      messageApi.error(res.msg || "修改失败");
    }
  };

  const onQuota = async (values: QuotaForm) => {
    if (!quotaTarget) return;
    setSaving(true);
    try {
      const res = await bucketService.update(quotaTarget.name, { quotaBytes: toBytes(values) });
      if (res?.code === 200) {
        messageApi.success(`「${quotaTarget.name}」的容量配额已更新`);
        setQuotaTarget(null);
        void load();
      } else if (res) {
        messageApi.error(res.msg || "修改失败");
      }
    } finally {
      setSaving(false);
    }
  };

  // 先按「桶必须为空」删；桶里有东西时再问一次要不要连文件一起删
  const onDelete = (row: Bucket) => {
    Modal.confirm({
      title: `删除存储桶「${row.name}」`,
      content: "桶里有文件时删不掉。确定删除吗？",
      okText: "删除",
      okButtonProps: { danger: true },
      cancelText: "取消",
      onOk: async () => {
        const res = await bucketService.remove(row.name, false);
        if (res?.code === 200) {
          messageApi.success("已删除");
          void load();
          return;
        }
        if (res?.code === 409) {
          Modal.confirm({
            title: `存储桶「${row.name}」里还有文件`,
            content: "要连里面的文件一起删除吗？删掉以后找不回来。",
            okText: "连文件一起删除",
            okButtonProps: { danger: true },
            cancelText: "取消",
            onOk: async () => {
              const forced = await bucketService.remove(row.name, true);
              if (forced?.code === 200) {
                messageApi.success("已删除");
                void load();
              } else if (forced) {
                messageApi.error(forced.msg || "删除失败");
              }
            },
          });
        }
      },
    });
  };

  const columns: TableProps<Bucket>["columns"] = [
    {
      title: "名称",
      dataIndex: "name",
      render: (name: string) => (
        <span className="obj-name" onClick={() => navigate(`/buckets/${encodeURIComponent(name)}`)}>
          <FolderOpenOutlined />
          <span>{name}</span>
        </span>
      ),
    },
    {
      title: "访问级别",
      dataIndex: "publicRead",
      width: superUser ? 150 : 110,
      render: (publicRead: boolean, row) => (
        <Space size={8}>
          {/* 公开读的开关只有超级管理员能改；普通用户只看得到状态 */}
          {superUser && (
            <Switch
              size="small"
              checked={publicRead}
              loading={saving}
              onChange={(checked) => {
                setSaving(true);
                void onTogglePublic(row, checked).finally(() => setSaving(false));
              }}
            />
          )}
          {publicRead ? <Tag color="blue">公开读</Tag> : <Tag>私有</Tag>}
        </Space>
      ),
    },
    // 普通用户只看得到被授权的桶，这里直接告诉他自己在桶里能做什么
    ...(!superUser
      ? [
          {
            title: "我的权限" as const,
            key: "mine" as const,
            width: 100,
            render: (_: unknown, row: Bucket) => (
              <Tag color={canWriteBucket(me, row.name) ? "blue" : "green"} style={{ marginInlineEnd: 0 }}>
                {canWriteBucket(me, row.name) ? "读写" : "只读"}
              </Tag>
            ),
          },
        ]
      : []),
    {
      title: "容量配额",
      dataIndex: "quotaBytes",
      width: 170,
      render: (quota: number, row) => {
        if (!quota) return <span style={{ color: "var(--tl-text-faint)" }}>不限</span>;
        const used = Math.min(100, Math.round((row.size / quota) * 100));
        return (
          <span>
            <span className="mono">{formatSize(quota)}</span>
            <span style={{ color: used >= 90 ? "var(--tl-stamp-red)" : "var(--tl-text-faint)" }}> · 已用 {used}%</span>
          </span>
        );
      },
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
      title: "创建时间",
      dataIndex: "createTime",
      width: 170,
      render: (t: string) => formatTime(t),
    },
    {
      title: "操作",
      key: "actions",
      width: superUser ? 215 : 90,
      fixed: "right",
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button
            type="link"
            size="small"
            icon={<FolderOpenOutlined />}
            onClick={() => navigate(`/buckets/${encodeURIComponent(row.name)}`)}
          >
            文件
          </Button>
          {superUser && (
            <Button
              type="link"
              size="small"
              onClick={() => {
                const { value, unit } = splitBytes(row.quotaBytes);
                quotaForm.setFieldsValue(row.quotaBytes ? { kind: "limit", value, unit } : { kind: "none", value: 10, unit: "GB" });
                setQuotaTarget(row);
              }}
            >
              设置配额
            </Button>
          )}
          {superUser && (
            <Button type="link" size="small" danger onClick={() => onDelete(row)}>
              删除
            </Button>
          )}
        </Space>
      ),
    },
  ];

  const quotaFields = (
    <>
      <Form.Item label="容量配额" name="kind">
        <Radio.Group
          options={[
            { value: "none", label: "不限" },
            { value: "limit", label: "限定容量" },
          ]}
        />
      </Form.Item>
      <Form.Item noStyle shouldUpdate={(prev: QuotaForm, cur: QuotaForm) => prev.kind !== cur.kind}>
        {({ getFieldValue }) =>
          getFieldValue("kind") === "limit" ? (
            <Space size={8}>
              <Form.Item
                name="value"
                rules={[
                  { required: true, message: "填容量" },
                  { type: "number", min: 0.01, message: "容量要大于 0" },
                ]}
              >
                <InputNumber min={0.01} style={{ width: 160 }} />
              </Form.Item>
              <Form.Item name="unit">
                <Select style={{ width: 80 }} options={UNIT_OPTIONS} />
              </Form.Item>
            </Space>
          ) : null
        }
      </Form.Item>
    </>
  );

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <div>
          <h2>{t("buckets.title")}</h2>
          {superUser ? (
            <p>{t("buckets.subtitleAdmin")}</p>
          ) : (
            <p>{t("buckets.subtitleUser")}</p>
          )}
        </div>
        {superUser && (
          <Space>
            <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
              刷新
            </Button>
            <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>
              新建存储桶
            </Button>
          </Space>
        )}
      </div>
      <Card>
        <Table<Bucket>
          rowKey="name"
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
          // 各列写死宽度，名称列吃掉剩余空间；窗口太窄时才出现横向滚动
          scroll={{ x: "max-content" }}
          locale={{ emptyText: superUser ? "还没有存储桶，点右上角新建一个" : "还没有你能访问的存储桶。找管理员给你授权，或者把你加进用户组" }}
        />
      </Card>

      <Modal
        title="新建存储桶"
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText="创建"
        cancelText="取消"
        confirmLoading={saving}
        destroyOnHidden
      >
        <Form
          form={form}
          layout="vertical"
          requiredMark={false}
          initialValues={{ kind: "none", value: 10, unit: "GB" }}
          onFinish={onCreate}
          style={{ marginTop: 16 }}
        >
          <Form.Item
            label="名称"
            name="name"
            extra="创建后不能修改名称。"
            rules={[
              { required: true, message: "请输入存储桶名称" },
              { validator: (_, value: string) => (nameError(value) ? Promise.reject(new Error(nameError(value)!)) : Promise.resolve()) },
            ]}
            normalize={(value: string) => value.trim().toLowerCase()}
          >
            <Input placeholder="例如 photos" maxLength={63} autoFocus />
          </Form.Item>
          {quotaFields}
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            设置「<span className="mono">{quotaTarget?.name}</span>」的容量配额
          </span>
        }
        open={!!quotaTarget}
        onCancel={() => setQuotaTarget(null)}
        onOk={() => quotaForm.submit()}
        okText="保存"
        cancelText="取消"
        confirmLoading={saving}
        destroyOnHidden
      >
        <Form form={quotaForm} layout="vertical" requiredMark={false} onFinish={onQuota} style={{ marginTop: 16 }}>
          {quotaFields}
        </Form>
        {quotaTarget && quotaTarget.size > 0 && (
          <div style={{ color: "var(--tl-text-faint)", fontSize: 12 }}>
            这个桶现在用了 {formatSize(quotaTarget.size)}。把配额调到比已用空间还小不会删文件，只是不能再往里放新文件。
          </div>
        )}
      </Modal>
    </div>
  );
};

export default Buckets;
