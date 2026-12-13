import { Space, Tag } from "antd";
import type { Grant } from "@/types";
import { describeGrant } from "@/utils/grants";
import { useI18n } from "@/contexts/I18nContext";

const PERM_COLOR: Record<string, string> = {
  readonly: "green",
  readwrite: "blue",
  admin: "purple",
};

/** 把一组授权画成标签；没有授权时显示一个灰色的「无」 */
const GrantTags: React.FC<{ grants?: Grant[] | null }> = ({ grants }) => {
  const { t } = useI18n();
  if (!grants?.length) return <span style={{ color: "var(--tl-text-faint)" }}>{t("无")}</span>;
  return (
    <Space size={[4, 4]} wrap>
      {grants.map((g, i) => (
        <Tag key={i} color={PERM_COLOR[g.perm] || "default"} style={{ marginInlineEnd: 0 }}>
          {describeGrant(g)}
        </Tag>
      ))}
    </Space>
  );
};

export default GrantTags;
