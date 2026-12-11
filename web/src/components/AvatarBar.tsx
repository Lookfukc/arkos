// 顶栏头像：头像地址是完整的 http(s) 地址或 data: 图片时显示图片，否则显示名字的第一个字。
import { Avatar } from "antd";

interface Props {
  src?: string | null;
  /** 首字符来源：昵称或姓名 */
  name?: string;
  size?: number;
}

const AvatarBar: React.FC<Props> = ({ src, name, size = 32 }) => {
  const usable = !!src && /^(https?:|data:)/i.test(src);
  return (
    <Avatar size={size} src={usable ? src : undefined}>
      {name?.charAt(0)}
    </Avatar>
  );
};

export default AvatarBar;
