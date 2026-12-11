// 浩瀚星空 canvas：数百颗微星分层闪烁 + 缓慢视差漂移 + 偶发流星
// 填满父容器 父容器需 position: relative
import { useEffect, useRef } from "react";

interface Props {
  /** 星星密度 每万像素一颗 默认 120 */
  density?: number;
  /** 流星平均间隔秒 0 关闭 默认 7 */
  meteorInterval?: number;
}

interface Star {
  x: number;
  y: number;
  r: number;      // 半径
  a: number;      // 基础亮度
  tw: number;     // 闪烁速度
  phase: number;  // 闪烁相位
  depth: number;  // 视差层 0 远 1 近
}

interface Meteor {
  x: number;
  y: number;
  vx: number;
  vy: number;
  life: number;   // 0-1 剩余生命
  len: number;    // 尾长
}

const Starfield: React.FC<Props> = ({ density = 120, meteorInterval = 7 }) => {
  const ref = useRef<HTMLCanvasElement>(null);

  useEffect(() => {
    const canvas = ref.current;
    if (!canvas) return;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    let w = 0;
    let h = 0;
    let raf = 0;
    let stars: Star[] = [];
    let meteors: Meteor[] = [];
    let nextMeteor = performance.now() + meteorInterval * 1000;
    const dpr = Math.min(2, window.devicePixelRatio || 1);

    const resize = () => {
      const rect = canvas.parentElement!.getBoundingClientRect();
      w = rect.width;
      h = rect.height;
      canvas.width = w * dpr;
      canvas.height = h * dpr;
      canvas.style.width = `${w}px`;
      canvas.style.height = `${h}px`;
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      const count = Math.floor((w * h) / 10000) * Math.max(1, Math.round(density / 120));
      stars = Array.from({ length: count }, () => ({
        x: Math.random() * w,
        y: Math.random() * h,
        r: Math.random() * 1.1 + 0.3,
        a: Math.random() * 0.5 + 0.25,
        tw: Math.random() * 1.5 + 0.4,
        phase: Math.random() * Math.PI * 2,
        depth: Math.random(),
      }));
    };

    // 从画面外斜切入 划向左下
    const spawnMeteor = () => {
      const startX = w * (0.35 + Math.random() * 0.6);
      const startY = -20;
      const speed = 9 + Math.random() * 5;
      const angle = Math.PI * (0.72 + Math.random() * 0.1); // 约 130-150 度
      meteors.push({
        x: startX,
        y: startY,
        vx: Math.cos(angle) * speed,
        vy: -Math.sin(angle) * speed,
        life: 1,
        len: 110 + Math.random() * 80,
      });
      nextMeteor = performance.now() + (meteorInterval * (0.5 + Math.random())) * 1000;
    };

    const step = (now: number) => {
      ctx.clearRect(0, 0, w, h);
      const t = now / 1000;

      // 星星：闪烁 + 按 depth 缓慢漂移（近层快 远层慢 形成视差）
      for (const s of stars) {
        const alpha = s.a * (0.55 + 0.45 * Math.sin(t * s.tw + s.phase));
        ctx.fillStyle = `rgba(200, 226, 255, ${alpha})`;
        ctx.beginPath();
        ctx.arc(s.x, s.y + Math.sin(t * 0.05 + s.phase) * s.depth * 6, s.r, 0, Math.PI * 2);
        ctx.fill();
        // 较亮的星加一点辉光
        if (s.r > 1.1) {
          ctx.fillStyle = `rgba(140, 190, 255, ${alpha * 0.18})`;
          ctx.beginPath();
          ctx.arc(s.x, s.y, s.r * 3.2, 0, Math.PI * 2);
          ctx.fill();
        }
      }

      // 流星：头部亮点 + 渐隐尾迹
      if (meteorInterval > 0 && now >= nextMeteor) spawnMeteor();
      meteors = meteors.filter((m) => m.life > 0);
      for (const m of meteors) {
        m.x += m.vx;
        m.y += m.vy;
        m.life -= 0.012;
        const tailX = m.x - (m.vx / Math.hypot(m.vx, m.vy)) * m.len;
        const tailY = m.y - (m.vy / Math.hypot(m.vx, m.vy)) * m.len;
        const grad = ctx.createLinearGradient(m.x, m.y, tailX, tailY);
        grad.addColorStop(0, `rgba(220, 240, 255, ${0.85 * m.life})`);
        grad.addColorStop(1, "rgba(220, 240, 255, 0)");
        ctx.strokeStyle = grad;
        ctx.lineWidth = 1.6;
        ctx.beginPath();
        ctx.moveTo(m.x, m.y);
        ctx.lineTo(tailX, tailY);
        ctx.stroke();
        // 头部光核
        ctx.fillStyle = `rgba(255, 255, 255, ${0.9 * m.life})`;
        ctx.beginPath();
        ctx.arc(m.x, m.y, 1.6, 0, Math.PI * 2);
        ctx.fill();
      }

      raf = requestAnimationFrame(step);
    };

    resize();
    raf = requestAnimationFrame(step);
    const ro = new ResizeObserver(resize);
    ro.observe(canvas.parentElement!);
    return () => {
      cancelAnimationFrame(raf);
      ro.disconnect();
    };
  }, [density, meteorInterval]);

  return <canvas ref={ref} className="starfield" />;
};

export default Starfield;
