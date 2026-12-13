// 授权编辑器：用户、用户组、访问密钥三处共用。一行一条「存储桶 + 前缀 + 权限」。
import { Button, Form, Input, Select, Space } from "antd";
import { MinusCircleOutlined, PlusOutlined } from "@ant-design/icons";
import { useMemo } from "react";
import type { Grant, Perm } from "@/types";
import { maxPermWithin, permOptions } from "@/utils/grants";
import { useI18n } from "@/contexts/I18nContext";

const RANK: Record<Perm, number> = { readonly: 1, readwrite: 2, admin: 3 };

// 给用户和用户组授权时不提供「管理」：管理存储桶（建桶、删桶、设配额）是超级管理员的事

interface GrantRowProps {
  index: number;
  name: string;
  bucketOptions: { value: string; label: string }[];
  permOptions: { value: Perm; label: string }[];
  limits?: Grant[];
  onRemove: () => void;
}

function GrantRow({ index, name, bucketOptions, permOptions, limits, onRemove }: GrantRowProps) {
  const { t } = useI18n();
  const form = Form.useFormInstance();
  // Form.List 内部子 Form.Item 的 name 是相对路径 [index, k]；useWatch / setFields 用绝对路径 [name, index, k]
  const fieldName = (k: string) => [index, k];
  const fullPath = (k: string) => [name, index, k];
  const bucket: string = Form.useWatch(fullPath("bucket"), form) ?? "";
  const prefix: string = Form.useWatch(fullPath("prefix"), form) ?? "";
  // 给了上限就只能在上限之内选；没给上限（超级管理员）就是全部选项
  const ceiling = maxPermWithin(limits, bucket, prefix);
  const options = limits ? permOptions.filter((p) => ceiling !== null && RANK[p.value] <= RANK[ceiling]) : permOptions;
  const outOfRange = (value: string) => limits && maxPermWithin(limits, bucket, value ?? "") === null;

  return (
    <Space align="baseline" wrap>
      <Form.Item
        name={fieldName("bucket")}
        rules={[{ required: true, message: t("选一个存储桶") }]}
        style={{ marginBottom: 8 }}
      >
        <Select style={{ width: 180 }} options={bucketOptions} />
      </Form.Item>
      <Form.Item
        name={fieldName("prefix")}
        rules={
          limits
            ? [{ validator: (_, value: string) => (outOfRange(value) ? Promise.reject(new Error(t("超出权限范围"))) : Promise.resolve()) }]
            : []
        }
        style={{ marginBottom: 8 }}
      >
        <Input style={{ width: 200 }} placeholder={t("前缀，留空 = 整个桶")} disabled={bucket === "*"} />
      </Form.Item>
      <Form.Item
        name={fieldName("perm")}
        rules={[
          { required: true, message: t("选权限") },
          {
            validator: (_, value: Perm) =>
              limits && (ceiling === null || RANK[value] > RANK[ceiling])
                ? Promise.reject(new Error(t("超出权限范围")))
                : Promise.resolve(),
          },
        ]}
        style={{ marginBottom: 8 }}
      >
        <Select
          style={{ width: 120 }}
          options={options}
          onChange={(value: Perm) => {
            // 选了「管理」就是全部存储桶，桶和前缀不让再填
            if (value !== "admin") return;
            form.setFields([{ name: fullPath("bucket"), value: "*" }, { name: fullPath("prefix"), value: "" }]);
          }}
        />
      </Form.Item>
      <Button type="text" danger icon={<MinusCircleOutlined />} onClick={onRemove} />
    </Space>
  );
}

interface GrantEditorProps {
  /** 这组授权在表单里的字段名，默认 grants */
  name?: string;
  /** 能选的存储桶 */
  buckets: string[];
  /** 能不能选「管理」。默认可以 */
  allowAdmin?: boolean;
  /** 可选范围的上限：普通用户给自己的密钥授权时，不能超出他自己的权限 */
  limits?: Grant[];
  /** 一条授权都没有时显示的说明 */
  emptyText?: string;
}

const GrantEditor: React.FC<GrantEditorProps> = ({ name = "grants", buckets, allowAdmin = true, limits, emptyText }) => {
  const { t } = useI18n();
  const bucketOptions = useMemo(() => {
    const names = (limits ? buckets.filter((b) => maxPermWithin(limits, b, "") !== null) : buckets).map((b) => ({ value: b, label: b }));
    const all = !limits || maxPermWithin(limits, "*", "") !== null;
    return [...(all ? [{ value: "*", label: t("overview.allBuckets") }] : []), ...names];
  }, [buckets, limits, t]);
  const options = allowAdmin ? permOptions() : permOptions().filter((p) => p.value !== "admin");
  const first = bucketOptions[0]?.value ?? "*";

  // 新增的一行默认取这个桶上能到的最高权限（不提供「管理」时到读写为止），免得一上来就超出范围
  const newRow = (): Grant => {
    const top = maxPermWithin(limits, first, "") ?? "readonly";
    return { bucket: first, prefix: "", perm: top === "admin" && !allowAdmin ? "readwrite" : top };
  };

  return (
    <Form.List name={name}>
      {(fields, { add, remove }) => (
        <>
          {fields.map((f) => (
            <GrantRow
              key={f.key}
              index={f.name}
              name={name}
              bucketOptions={bucketOptions}
              permOptions={options}
              limits={limits}
              onRemove={() => remove(f.name)}
            />
          ))}
          <Button type="dashed" icon={<PlusOutlined />} onClick={() => add(newRow())} disabled={!bucketOptions.length}>
            {t("添加一条授权")}</Button>
          {!fields.length && emptyText && (
            <div style={{ marginTop: 8, color: "var(--tl-text-faint)", fontSize: 12 }}>{emptyText}</div>
          )}
        </>
      )}
    </Form.List>
  );
};

export default GrantEditor;
