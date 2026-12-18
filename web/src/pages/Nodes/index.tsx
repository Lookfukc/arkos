import React, { useCallback, useEffect, useState } from "react";
import {
  Alert,
  Button,
  Card,
  Col,
  Popconfirm,
  Row,
  Select,
  Space,
  Statistic,
  Switch,
  Table,
  Tag,
  Typography,
  message,
} from "antd";
import type { ColumnsType } from "antd/es/table";
import { DeleteOutlined, ReloadOutlined } from "@ant-design/icons";
import clusterService, { type ClusterInfo, type ClusterNode } from "@/api/service/clusterService";
import { useI18n } from "@/contexts/I18nContext";
import { formatSize } from "@/utils/formatSize";
import { formatTime } from "@/utils/time";

const Nodes: React.FC = () => {
  const { t } = useI18n();
  const [info, setInfo] = useState<ClusterInfo | null>(null);
  const [loading, setLoading] = useState(false);
  const [savingReplicas, setSavingReplicas] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await clusterService.get();
      if (res?.data) setInfo(res.data);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    load();
  }, [load]);

  const handleReplicasChange = async (value: number) => {
    setSavingReplicas(true);
    try {
      await clusterService.setReplicas(value);
      message.success(t("副本数已更新，后台将逐步补齐或清理副本"));
      await load();
    } finally {
      setSavingReplicas(false);
    }
  };

  const handleToggleVoter = async (node: ClusterNode, checked: boolean) => {
    setBusyId(node.id);
    try {
      await clusterService.setVoter(node.id, checked);
      message.success(checked ? t("已授予投票权") : t("已取消投票权"));
      await load();
    } finally {
      setBusyId(null);
    }
  };

  const handleRemove = async (node: ClusterNode) => {
    setBusyId(node.id);
    try {
      await clusterService.removeNode(node.id);
      message.success(t("节点已移除"));
      await load();
    } finally {
      setBusyId(null);
    }
  };

  const nodes = info?.nodes ?? [];
  const onlineCount = nodes.filter((n) => n.status === "online").length;
  const health = info?.health ?? { shards: 0, volumes: 0, underReplicated: 0, unavailable: 0 };

  const statusTag = (status: string) => {
    if (status === "online") return <Tag color="success">{t("在线")}</Tag>;
    if (status === "removing") return <Tag color="warning">{t("移除中")}</Tag>;
    return <Tag color="error">{t("离线")}</Tag>;
  };

  const columns: ColumnsType<ClusterNode> = [
    {
      title: t("节点名"),
      dataIndex: "id",
      key: "id",
      render: (id: string, record) => (
        <Space size={6} wrap>
          <Typography.Text strong>{id}</Typography.Text>
          {record.isLeader && <Tag color="blue">{t("主节点")}</Tag>}
          {record.isSelf && <Tag>{t("当前节点")}</Tag>}
        </Space>
      ),
    },
    {
      title: t("内部地址"),
      dataIndex: "addr",
      key: "addr",
      render: (addr: string) => <Typography.Text code>{addr || "-"}</Typography.Text>,
    },
    {
      title: t("状态"),
      dataIndex: "status",
      key: "status",
      width: 100,
      render: (status: string) => statusTag(status),
    },
    {
      title: t("投票权"),
      dataIndex: "voter",
      key: "voter",
      width: 110,
      render: (voter: boolean, record) => (
        <Switch
          size="small"
          checked={voter}
          loading={busyId === record.id}
          disabled={nodes.length <= 1 || record.status !== "online"}
          onChange={(checked) => handleToggleVoter(record, checked)}
        />
      ),
    },
    {
      title: t("卷占用"),
      dataIndex: "volBytes",
      key: "volBytes",
      render: (bytes: number) => formatSize(bytes || 0),
    },
    {
      title: t("磁盘剩余 / 总量"),
      key: "disk",
      render: (_, record) =>
        record.diskTotal > 0
          ? `${formatSize(record.diskFree)} / ${formatSize(record.diskTotal)}`
          : "-",
    },
    {
      title: t("版本"),
      dataIndex: "version",
      key: "version",
      render: (v: string) => v || "-",
    },
    {
      title: t("最近心跳"),
      dataIndex: "lastSeen",
      key: "lastSeen",
      render: (v: string) => formatTime(v),
    },
    {
      title: t("common.actions"),
      key: "action",
      width: 100,
      render: (_, record) => (
        <Popconfirm
          title={t("确认移除该离线节点吗")}
          description={t("移除后将摘掉该节点的副本登记，缺失的副本由后台控制器自动补齐")}
          disabled={record.isSelf || record.status === "online"}
          onConfirm={() => handleRemove(record)}
        >
          <Button
            type="link"
            danger
            size="small"
            icon={<DeleteOutlined />}
            loading={busyId === record.id}
            disabled={record.isSelf || record.status === "online"}
          >
            {t("移除")}
          </Button>
        </Popconfirm>
      ),
    },
  ];

  return (
    <Space direction="vertical" size={16} style={{ width: "100%" }}>
      {health.unavailable > 0 && (
        <Alert
          type="error"
          showIcon
          message={t("当前有 {n} 个分区没有任何在线副本，这些分区里的对象暂时读写不了", {
            n: health.unavailable,
          })}
        />
      )}

      <Row gutter={[16, 16]}>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("在线节点")}
              value={onlineCount}
              suffix={`/ ${nodes.length}`}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic title={t("元数据分区数")} value={health.shards} />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("缺副本分区数")}
              value={health.underReplicated}
              valueStyle={health.underReplicated > 0 ? { color: "#d48806" } : undefined}
            />
          </Card>
        </Col>
        <Col xs={24} sm={12} md={6}>
          <Card size="small">
            <Statistic
              title={t("不可用分区数")}
              value={health.unavailable}
              valueStyle={health.unavailable > 0 ? { color: "#cf1322" } : undefined}
            />
          </Card>
        </Col>
      </Row>

      <Card
        title={t("集群节点")}
        extra={
          <Space>
            <span>{t("目标副本数")}</span>
            <Select
              size="small"
              style={{ width: 90 }}
              value={info?.replicas ?? 1}
              loading={savingReplicas}
              onChange={handleReplicasChange}
              options={[
                { value: 1, label: t("1 份") },
                { value: 2, label: t("2 份") },
                { value: 3, label: t("3 份") },
              ]}
            />
            <Button icon={<ReloadOutlined />} onClick={load} loading={loading}>
              {t("common.refresh")}
            </Button>
          </Space>
        }
      >
        <Table<ClusterNode>
          rowKey="id"
          loading={loading}
          columns={columns}
          dataSource={nodes}
          pagination={false}
          scroll={{ x: 960 }}
        />
      </Card>
    </Space>
  );
};

export default Nodes;
