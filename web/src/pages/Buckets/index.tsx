import { Button, Card, Form, Input, Modal, Popconfirm, Space, Switch, Table, Tag, message, type TableProps } from "antd";
import { FolderOpenOutlined, PlusOutlined, ReloadOutlined } from "@ant-design/icons";
import { useCallback, useEffect, useState } from "react";
import { useNavigate } from "react-router-dom";
import bucketService from "@/api/service/bucketService";
import type { Bucket } from "@/types";
import { formatSize } from "@/utils/formatSize";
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

const Buckets: React.FC = () => {
  const navigate = useNavigate();
  const [messageApi, contextHolder] = message.useMessage();
  const [rows, setRows] = useState<Bucket[]>([]);
  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [open, setOpen] = useState(false);
  const [form] = Form.useForm<{ name: string }>();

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

  const onCreate = async (values: { name: string }) => {
    setSaving(true);
    try {
      const res = await bucketService.create(values.name);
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
      width: 190,
      render: (publicRead: boolean, row) => (
        <Space size={8}>
          <Switch
            size="small"
            checked={publicRead}
            loading={saving}
            onChange={(checked) => {
              setSaving(true);
              void onTogglePublic(row, checked).finally(() => setSaving(false));
            }}
          />
          {publicRead ? <Tag color="blue">公开读</Tag> : <Tag>私有</Tag>}
        </Space>
      ),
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
      width: 150,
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
          <Button type="link" size="small" danger onClick={() => onDelete(row)}>
            删除
          </Button>
        </Space>
      ),
    },
  ];

  return (
    <div>
      {contextHolder}
      <div className="page-head">
        <h2>存储桶</h2>
        <Space>
          <Button icon={<ReloadOutlined />} onClick={() => void load()} loading={loading}>
            刷新
          </Button>
          <Button type="primary" icon={<PlusOutlined />} onClick={() => setOpen(true)}>
            新建存储桶
          </Button>
        </Space>
      </div>
      <Card>
        <Table<Bucket>
          rowKey="name"
          size="middle"
          loading={loading}
          dataSource={rows}
          columns={columns}
          pagination={false}
          locale={{ emptyText: "还没有存储桶，点右上角新建一个" }}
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
        <Form form={form} layout="vertical" requiredMark={false} onFinish={onCreate} style={{ marginTop: 16 }}>
          <Form.Item
            label="名称"
            name="name"
            extra="创建后不能改名。会出现在访问地址里，建议只用小写字母、数字和短横线。"
            rules={[
              { required: true, message: "请输入存储桶名称" },
              { validator: (_, value: string) => (nameError(value) ? Promise.reject(new Error(nameError(value)!)) : Promise.resolve()) },
            ]}
            normalize={(value: string) => value.trim().toLowerCase()}
          >
            <Input placeholder="例如 photos" maxLength={63} autoFocus />
          </Form.Item>
        </Form>
      </Modal>
    </div>
  );
};

export default Buckets;
