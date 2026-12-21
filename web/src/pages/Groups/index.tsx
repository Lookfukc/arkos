import { Button, Card, Checkbox, Form, Input, Modal, Popconfirm, Select, Space, Table, Tag, Tooltip, message, type TableProps } from "antd";
import { PlusOutlined, ReloadOutlined, TeamOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useMemo, useState } from "react";
import userService from "@/api/service/userService";
import bucketService from "@/api/service/bucketService";
import groupService, { type GroupPayload } from "@/api/service/groupService";
import GrantEditor from "@/components/GrantEditor";
import GrantTags from "@/components/GrantTags";
import type { Admin, Grant, Restriction, UserGroup } from "@/types";
import { formatTime } from "@/utils/time";
import { RESTRICTIONS, restrictionDesc, restrictionLabel } from "@/utils/perm";
import { useI18n } from "@/contexts/I18nContext";
import "../console.scss";

interface GroupForm {
  name: string;
  description: string;
  grants: Grant[];
  memberIds: number[];
  restrictions: Restriction[];
}

const Groups: React.FC = () => {
  const { t } = useI18n();
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<UserGroup[]>([]);
  const [users, setUsers] = useState<Admin[]>([]);
  const [buckets, setBuckets] = useState<string[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [open, setOpen] = useState(false);
  const [editing, setEditing] = useState<UserGroup | null>(null);
  const [form] = Form.useForm<GroupForm>();

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await groupService.list();
      if (res?.code === 200) setRows(Array.isArray(res.data) ? res.data : []);
      else if (res) messageApi.error(res.msg || t("读取用户组失败"));
    } finally {
      setLoading(false);
    }
  }, [messageApi, t]);

  useEffect(() => {
    void load();
    userService.list().then((res) => {
      if (res?.code === 200 && Array.isArray(res.data)) setUsers(res.data);
    });
    bucketService.list().then((res) => {
      if (res?.code === 200 && Array.isArray(res.data)) setBuckets(res.data.map((b) => b.name));
    });
  }, [load]);

  // 超级管理员不需要进组：他的权限本来就不受授权限制
  const memberOptions = useMemo(
    () => users.filter((u) => u.role === "user").map((u) => ({ value: u.id, label: u.userName })),
    [users],
  );
  const nameOf = (id: number) => users.find((u) => u.id === id)?.userName ?? `#${id}`;

  const openCreate = () => {
    setEditing(null);
    form.setFieldsValue({ name: "", description: "", grants: [], memberIds: [], restrictions: [] });
    setOpen(true);
  };

  const openEdit = (row: UserGroup) => {
    setEditing(row);
    form.setFieldsValue({
      name: row.name,
      description: row.description ?? "",
      grants: row.grants ?? [],
      memberIds: row.memberIds ?? [],
      restrictions: row.restrictions ?? [],
    });
    setOpen(true);
  };

  const onSubmit = async (values: GroupForm) => {
    const payload: GroupPayload = {
      name: values.name.trim(),
      description: values.description?.trim() ?? "",
      grants: values.grants ?? [],
      memberIds: values.memberIds ?? [],
      // 服务端不收这个字段时按「不改」处理，所以每次都把它带上
      restrictions: values.restrictions ?? [],
    };
    setSaving(true);
    try {
      const res = editing ? await groupService.update(editing.id, payload) : await groupService.create(payload);
      if (res?.code === 200) {
        messageApi.success(t("用户组已保存"));
        setOpen(false);
        void load();
      } else if (res) {
        messageApi.error(res.msg || t("保存失败"));
      }
    } finally {
      setSaving(false);
    }
  };

  const onDelete = async (row: UserGroup) => {
    const res = await groupService.remove(row.id);
    if (res?.code === 200) {
      messageApi.success(t("用户组已删除"));
      void load();
    } else if (res) {
      messageApi.error(res.msg || t("删除失败"));
    }
  };

  const columns: TableProps<UserGroup>["columns"] = [
    {
      // 名称下面一行小字是说明：单独占一列的话，1280 宽的窗口里放不下「界面限制」列
      title: t("common.name"),
      dataIndex: "name",
      width: 250,
      render: (name: string, row) => (
        <div>
          <Space size={6}>
            <TeamOutlined />
            <span>{name}</span>
          </Space>
          {row.description ? (
            <div className="group-desc" title={row.description}>
              {row.description}
            </div>
          ) : null}
        </div>
      ),
    },
    {
      title: t("成员"),
      dataIndex: "memberIds",
      width: 150,
      render: (ids: number[]) => {
        const names = (ids ?? []).map(nameOf);
        if (!names.length) return "—";
        return (
          <Tooltip title={names.join("、")}>
            <Space size={[4, 4]} wrap>
              {names.slice(0, 3).map((n) => (
                <Tag key={n} style={{ marginInlineEnd: 0 }}>
                  {n}
                </Tag>
              ))}
              {names.length > 3 && <Tag style={{ marginInlineEnd: 0 }}>+{names.length - 3}</Tag>}
            </Space>
          </Tooltip>
        );
      },
    },
    {
      title: t("授权"),
      dataIndex: "grants",
      width: 260,
      render: (grants: Grant[]) => <GrantTags grants={grants} />,
    },
    {
      // 放在创建时间前面：这四列加起来正好填满 1280 宽窗口里「操作」左边的位置，创建时间要向右滚动才看得到
      title: t("界面限制"),
      dataIndex: "restrictions",
      width: 192,
      // 关掉的操作列成标签；一项都没关显示「无」
      render: (rs: Restriction[]) =>
        rs?.length ? (
          <Space size={[4, 4]} wrap>
            {RESTRICTIONS.filter((r) => rs.includes(r)).map((r) => (
              <Tag key={r} color="orange" style={{ marginInlineEnd: 0 }}>
                {restrictionLabel(r)}
              </Tag>
            ))}
          </Space>
        ) : (
          <span style={{ color: "var(--tl-text-faint)" }}>{t("无")}</span>
        ),
    },
    { title: t("common.createdAt"), dataIndex: "createTime", width: 170, render: (v: string) => formatTime(v) },
    {
      title: t("common.actions"),
      key: "actions",
      width: 110,
      fixed: "right",
      render: (_: unknown, row) => (
        <Space size={0}>
          <Button type="link" size="small" onClick={() => openEdit(row)}>
            {t("common.edit")}</Button>
          <Popconfirm
            title={t("确认删除用户组「{p1}」？", { p1: row.name })}
            description={t("删除后成员将失去该组权限，名下超出剩余权限的访问密钥将被停用")}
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
          <h2>{t("groups.title")}</h2>
          <p>{t("groups.subtitle")}</p>
        </div>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            {t("common.refresh")}</Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={openCreate}>
            {t("groups.new")}</Button>
        </Space>
      </div>
      <Card>
        <Table<UserGroup>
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
          scroll={{ x: 1132 }}
          locale={{ emptyText: t("还没有用户组，适合放「所有人都只能读某个桶」「运维组能写某个目录」这类共用权限") }}
        />
      </Card>

      <Modal
        title={editing ? t("编辑用户组") : t("groups.new")}
        open={open}
        onCancel={() => setOpen(false)}
        onOk={() => form.submit()}
        okText={t("common.save")}
        cancelText={t("common.cancel")}
        confirmLoading={saving}
        width={720}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" requiredMark={false} onFinish={(v) => void onSubmit(v)} style={{ marginTop: 16 }}>
          <Space size={16} style={{ display: "flex" }}>
            <Form.Item
              label={t("common.name")}
              name="name"
              rules={[
                { required: true, message: t("请输入用户组名称") },
                { max: 64, message: t("名称最多 64 个字") },
              ]}
              normalize={(v: string) => v.trim()}
              style={{ flex: 1 }}
            >
              <Input placeholder={t("例如 ops")} autoFocus />
            </Form.Item>
            <Form.Item label={t("说明")} name="description" rules={[{ max: 128, message: t("说明最多 128 个字") }]} style={{ flex: 1 }}>
              <Input placeholder={t("组说明（可选）")} />
            </Form.Item>
          </Space>
          <Form.Item label={t("成员")}>
            <Form.Item name="memberIds" noStyle>
              <Select
                mode="multiple"
                placeholder={t("选择成员")}
                options={memberOptions}
                optionFilterProp="label"
                maxTagCount="responsive"
              />
            </Form.Item>
          </Form.Item>
          <Form.Item label={t("授权")} style={{ marginBottom: 8 }}>
            <GrantEditor buckets={buckets} allowAdmin={false} />
          </Form.Item>
          <Form.Item
            label={t("界面限制")}
            name="restrictions"
            extra={t("勾选后，组内成员在控制台里看不到对应的按钮，直接调接口也会被拒绝；不影响他们用密钥走 S3 接口")}
          >
            <Checkbox.Group className="restriction-group">
              {RESTRICTIONS.map((code) => (
                <Checkbox key={code} value={code}>
                  <span className="restriction-option">
                    <span>{restrictionLabel(code)}</span>
                    <span className="restriction-desc">{restrictionDesc(code)}</span>
                  </span>
                </Checkbox>
              ))}
            </Checkbox.Group>
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
};

export default Groups;
