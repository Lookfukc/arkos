import { Button, Card, Form, Input, InputNumber, Modal, Popconfirm, Radio, Select, Space, Switch, Table, Tag, Tooltip, message, type TableProps } from "antd";
import { FolderOpenOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import bucketService from "@/api/service/bucketService";
import { useAuthStore } from "@/stores";
import { useI18n } from "@/contexts/I18nContext";
import type { Bucket } from "@/types";
import { formatSize } from "@/utils/formatSize";
import { isSuperAdmin, writablePrefixes } from "@/utils/perm";
import { formatTime } from "@/utils/time";
import "../console.scss";
import { t as tr } from "@/i18n/runtime";

// 和 S3 的命名规则一致：小写字母、数字、点、短横线，3–63 位，头尾是字母或数字
const NAME_RULE = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
const LOOKS_LIKE_IP = /^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$/;

function nameError(name: string): string | null {
  if (!NAME_RULE.test(name)) return tr("只能用小写字母、数字、点和短横线，3–63 位，头尾是字母或数字");
  if (name.includes("..") || name.includes(".-") || name.includes("-.")) return tr("不能有连续的点，点旁边不能挨着短横线");
  if (name.includes("-") && /^\d{1,3}-\d{1,3}-\d{1,3}-\d{1,3}$/.test(name)) return tr("不能长得像 IP 地址");
  if (LOOKS_LIKE_IP.test(name)) return tr("不能是 IP 地址");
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

/**
 * 用量数字。row.partial 为 true 表示只统计了当前用户有权查看的部分（他只有桶里某几条路径的权限），
 * 加一条虚线和提示，免得被当成整个桶的数字
 */
function usageCell(row: Bucket, text: string) {
  if (!row.partial) return <span className="mono">{text}</span>;
  return (
    <Tooltip title={tr("只统计你有权限查看的部分")}>
      <span className="mono usage-partial" tabIndex={0}>
        {text}
      </span>
    </Tooltip>
  );
}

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
        messageApi.error(res.msg || t("读取存储桶失败"));
      }
    } finally {
      setLoading(false);
    }
  }, [messageApi, t]);

  useEffect(() => {
    void load();
  }, [load]);

  const onCreate = async (values: { name: string } & QuotaForm) => {
    setSaving(true);
    try {
      const res = await bucketService.create(values.name, toBytes(values));
      if (res?.code === 200) {
        messageApi.success(t("存储桶「{p1}」已创建", { p1: values.name }));
        setOpen(false);
        form.resetFields();
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("创建失败"));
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
      messageApi.error(res.msg || t("修改失败"));
    }
  };

  const onQuota = async (values: QuotaForm) => {
    if (!quotaTarget) return;
    setSaving(true);
    try {
      const res = await bucketService.update(quotaTarget.name, { quotaBytes: toBytes(values) });
      if (res?.code === 200) {
        messageApi.success(t("「{p1}」的容量配额已更新", { p1: quotaTarget.name }));
        setQuotaTarget(null);
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("修改失败"));
      }
    } finally {
      setSaving(false);
    }
  };

  // 先按「桶必须为空」删；桶里有东西时再问一次要不要连文件一起删
  const onDelete = (row: Bucket) => {
    Modal.confirm({
      title: t("删除存储桶「{p1}」", { p1: row.name }),
      content: t("桶里有文件时删不掉，确定删除吗？"),
      okText: t("common.delete"),
      okButtonProps: { danger: true },
      cancelText: t("common.cancel"),
      onOk: async () => {
        const res = await bucketService.remove(row.name, false);
        if (res?.code === 200) {
          messageApi.success(t("已删除"));
          void load();
          return;
        }
        if (res?.code === 409) {
          Modal.confirm({
            title: t("存储桶「{p1}」里还有文件", { p1: row.name }),
            content: t("要连里面的文件一起删除吗？删掉以后找不回来"),
            okText: t("连文件一起删除"),
            okButtonProps: { danger: true },
            cancelText: t("common.cancel"),
            onOk: async () => {
              const forced = await bucketService.remove(row.name, true);
              if (forced?.code === 200) {
                messageApi.success(t("已删除"));
                void load();
              } else if (forced) {
                messageApi.error(forced.msg || t("删除失败"));
              }
            },
          });
        }
      },
    });
  };

  const columns: TableProps<Bucket>["columns"] = [
    {
      title: t("common.name"),
      dataIndex: "name",
      render: (name: string) => (
        <span className="obj-name" onClick={() => navigate(`/buckets/${encodeURIComponent(name)}`)}>
          <FolderOpenOutlined />
          <span>{name}</span>
        </span>
      ),
    },
    {
      title: t("访问级别"),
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
          {publicRead ? <Tag color="blue">{t("common.publicRead")}</Tag> : <Tag>{t("common.private")}</Tag>}
        </Space>
      ),
    },
    // 普通用户只看得到被授权的桶，这里直接告诉他自己在桶里能做什么
    ...(!superUser
      ? [
          {
            title: t("我的权限"),
            key: "mine" as const,
            width: 170,
            render: (_: unknown, row: Bucket) => {
              // 整个桶都能写 →「读写」；桶里全只读 →「只读」；只有某几个目录能写 →「部分读写」，下面把能写的位置列出来
              const places = writablePrefixes(me, row.name);
              const whole = places.includes("");
              return (
                <div>
                  <Tag color={places.length ? "blue" : "green"} style={{ marginInlineEnd: 0 }}>
                    {whole ? t("读写") : places.length ? t("部分读写") : t("只读")}
                  </Tag>
                  {!whole && places.length > 0 && (
                    <div className="mine-places mono" title={places.join("、")}>
                      {t("能写：{p1}", { p1: places.join("、") })}
                    </div>
                  )}
                </div>
              );
            },
          },
        ]
      : []),
    {
      title: t("容量配额"),
      dataIndex: "quotaBytes",
      width: 150,
      render: (quota: number, row) => {
        if (!quota) return <span style={{ color: "var(--tl-text-faint)" }}>{t("不限")}</span>;
        // 只看得到桶里一部分路径的人，手里的用量不是整个桶的，算不出「已用百分之几」，只给配额
        if (row.partial) return <span className="mono">{formatSize(quota)}</span>;
        const used = Math.min(100, Math.round((row.size / quota) * 100));
        return (
          <span>
            <span className="mono">{formatSize(quota)}</span>
            <span style={{ color: used >= 90 ? "var(--tl-stamp-red)" : "var(--tl-text-faint)" }}> {t("· 已用 {used}%", { used: used })}</span>
          </span>
        );
      },
    },
    {
      title: t("overview.objectCount"),
      dataIndex: "objects",
      width: 90,
      align: "right",
      render: (n: number, row) => usageCell(row, n.toLocaleString()),
    },
    {
      title: t("大小"),
      dataIndex: "size",
      width: 100,
      align: "right",
      render: (n: number, row) => usageCell(row, formatSize(n)),
    },
    {
      title: t("common.createdAt"),
      dataIndex: "createTime",
      width: 160,
      render: (v: string) => formatTime(v),
    },
    {
      title: t("common.actions"),
      key: "actions",
      width: superUser ? 205 : 90,
      fixed: "right",
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button
            type="link"
            size="small"
            icon={<FolderOpenOutlined />}
            onClick={() => navigate(`/buckets/${encodeURIComponent(row.name)}`)}
          >
            {t("文件")}</Button>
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
              {t("设置配额")}</Button>
          )}
          {superUser && (
            <Button type="link" size="small" danger onClick={() => onDelete(row)}>
              {t("common.delete")}</Button>
          )}
        </Space>
      ),
    },
  ];

  const quotaFields = (
    <>
      <Form.Item label={t("容量配额")} name="kind">
        <Radio.Group
          options={[
            { value: "none", label: t("不限") },
            { value: "limit", label: t("限定容量") },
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
                  { required: true, message: t("填容量") },
                  { type: "number", min: 0.01, message: t("容量要大于 0") },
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
        <Space>
          {/* 刷新谁都有；新建只有超级管理员有 */}
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}</Button>
          {superUser && (
            <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>
              {t("buckets.new")}</Button>
          )}
        </Space>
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
            showTotal: (total) => t("共 {total} 条", { total: total }),
          }}
          // 各列写死宽度，名称列吃掉剩余空间；窗口太窄时才出现横向滚动
          scroll={{ x: "max-content" }}
          locale={{ emptyText: superUser ? t("还没有存储桶，点右上角新建一个") : t("还没有你能访问的存储桶，找管理员给你授权，或者把你加进用户组") }}
        />
      </Card>

      <Modal
        title={t("buckets.new")}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText={t("创建")}
        cancelText={t("common.cancel")}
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
            label={t("common.name")}
            name="name"
            extra={t("创建后不能修改名称")}
            rules={[
              { required: true, message: t("请输入存储桶名称") },
              { validator: (_, value: string) => (nameError(value) ? Promise.reject(new Error(nameError(value)!)) : Promise.resolve()) },
            ]}
            normalize={(value: string) => value.trim().toLowerCase()}
          >
            <Input placeholder={t("例如 photos")} maxLength={63} autoFocus />
          </Form.Item>
          {quotaFields}
        </Form>
      </Modal>

      <Modal
        title={
          <span>
            {t("设置「")}<span className="mono">{quotaTarget?.name}</span>{t("」的容量配额")}</span>
        }
        open={!!quotaTarget}
        onCancel={() => setQuotaTarget(null)}
        onOk={() => quotaForm.submit()}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        destroyOnHidden
      >
        <Form form={quotaForm} layout="vertical" requiredMark={false} onFinish={onQuota} style={{ marginTop: 16 }}>
          {quotaFields}
        </Form>
        {quotaTarget && quotaTarget.size > 0 && (
          <div style={{ color: "var(--tl-text-faint)", fontSize: 12 }}>
            {t("这个桶现在用了 {p1}；把配额调到比已用空间还小不会删文件，只是不能再往里放新文件", { p1: formatSize(quotaTarget.size) })}</div>
        )}
      </Modal>
    </div>
  );
};

export default Buckets;
