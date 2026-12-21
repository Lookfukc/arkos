import { useEffect, useImperativeHandle, useRef } from "react";
import * as echarts from "echarts";
import type { EChartsOption } from "echarts";

export interface EChartHandle {
  /** 把画好的图导出成 PNG（data URL）。图还没画出来时返回 null。 */
  getImage: (opts?: { pixelRatio?: number; backgroundColor?: string }) => string | null;
}

interface Props {
  option: EChartsOption;
  height?: number;
  /** 拿到它就能把图导出成图片（见 EChartHandle） */
  ref?: React.Ref<EChartHandle>;
}

/** 轻量 ECharts 容器：自动响应容器尺寸变化与配置更新。 */
const EChart: React.FC<Props> = ({ option, height = 240, ref }) => {
  const elRef = useRef<HTMLDivElement | null>(null);
  const chartRef = useRef<echarts.ECharts | null>(null);

  useImperativeHandle(
    ref,
    () => ({
      getImage: (opts) =>
        chartRef.current?.getDataURL({
          type: "png",
          pixelRatio: opts?.pixelRatio ?? 2,
          backgroundColor: opts?.backgroundColor ?? "#ffffff",
        }) ?? null,
    }),
    [],
  );

  useEffect(() => {
    const el = elRef.current;
    if (!el) return;
    const inst = echarts.init(el);
    chartRef.current = inst;
    const ro = new ResizeObserver(() => inst.resize());
    ro.observe(el);
    return () => {
      ro.disconnect();
      inst.dispose();
      chartRef.current = null;
    };
  }, []);

  useEffect(() => {
    chartRef.current?.setOption(option, { notMerge: true });
  }, [option]);

  return <div ref={elRef} style={{ width: "100%", height }} />;
};

export default EChart;
