window.SpaceCharts = (function() {
    const U = window.SpaceUtils;
    const instances = {};

    function getThemeColors() {
        const dark = document.documentElement.getAttribute('data-theme') !== 'light';
        return {
            dark,
            canvas: dark ? '#14171d' : '#ffffff',
            text: dark ? '#f7f8fa' : '#0c111d',
            sub: dark ? '#a3aab8' : '#475467',
            muted: dark ? '#6c7382' : '#667085',
            grid: dark ? 'rgba(255,255,255,0.08)' : 'rgba(15,23,42,0.08)',
            tooltipBg: dark ? '#14171d' : '#ffffff',
            tooltipBorder: dark ? 'rgba(255,255,255,0.16)' : 'rgba(15,23,42,0.14)',
            accent: dark ? '#a3ff12' : '#65c400',
            teal: dark ? '#2dd4bf' : '#0d9488'
        };
    }

    function getTonePalette(dark) {
        if (dark) {
            return [
                { bg: '#162413', selectedBg: '#1f3619', accent: '#a3ff12' },
                { bg: '#122626', selectedBg: '#173636', accent: '#2dd4bf' },
                { bg: '#152236', selectedBg: '#1c2f4a', accent: '#38bdf8' },
                { bg: '#201e36', selectedBg: '#2b2848', accent: '#818cf8' },
                { bg: '#292114', selectedBg: '#382c1a', accent: '#fbbf24' }
            ];
        }
        return [
            { bg: '#eefce0', selectedBg: '#dff7c5', accent: '#65c400' },
            { bg: '#e6f6f3', selectedBg: '#d2eee9', accent: '#0d9488' },
            { bg: '#eaf3ff', selectedBg: '#d7e8ff', accent: '#0284c7' },
            { bg: '#efedff', selectedBg: '#e1dcff', accent: '#6366f1' },
            { bg: '#fdf4e3', selectedBg: '#fae8c5', accent: '#d97706' }
        ];
    }

    function ensureChart(domId) {
        const el = document.getElementById(domId);
        if (!el || typeof echarts === 'undefined') return null;
        if (!instances[domId]) {
            instances[domId] = echarts.init(el);
        }
        return instances[domId];
    }

    function resizeAll() {
        Object.values(instances).forEach(ch => {
            try { ch.resize(); } catch (_) {}
        });
    }

    function renderFolderChart(domId, items, mode, activePath, onSelectItem, onDrillItem) {
        const chart = ensureChart(domId);
        if (!chart) return;
        const theme = getThemeColors();
        const tones = getTonePalette(theme.dark);
        const list = (items || []).filter(it => (it.size || 0) >= 0);

        chart.off('click');
        chart.off('dblclick');

        if (!list.length) {
            chart.setOption({
                title: {
                    text: '当前目录为空',
                    left: 'center',
                    top: 'middle',
                    textStyle: { color: theme.muted, fontSize: 13, fontWeight: 'normal' }
                },
                xAxis: { show: false },
                yAxis: { show: false },
                series: []
            }, true);
            return;
        }

        const totalSum = list.reduce((s, x) => s + (x.size || 0), 0) || 1;
        const isMobile = window.innerWidth <= 720;

        if (mode === 'treemap') {
            chart.setOption({
                tooltip: {
                    confine: true,
                    backgroundColor: theme.tooltipBg,
                    borderColor: theme.tooltipBorder,
                    textStyle: { color: theme.text, fontSize: 12 },
                    formatter: params => {
                        const d = params.data || {};
                        const kind = d.kind === 'folder' ? '目录（双击可进入）' : '文件';
                        const pct = (((d.rawSize || 0) / totalSum) * 100).toFixed(1);
                        return `<strong>${U.escapeHtml(d.name)}</strong><br/>${kind}<br/>占用：${U.formatBytes(d.rawSize)} (${pct}%)`;
                    }
                },
                series: [{
                    type: 'treemap',
                    left: 0,
                    right: 0,
                    top: 0,
                    bottom: 0,
                    roam: false,
                    nodeClick: false,
                    breadcrumb: { show: false },
                    label: {
                        show: true,
                        position: 'insideTopLeft',
                        padding: isMobile ? [6, 8] : [10, 12],
                        formatter: params => {
                            const d = params.data || {};
                            const pct = (((d.rawSize || 0) / totalSum) * 100).toFixed(1);
                            const prefix = d.kind === 'folder' ? '/' : '';
                            return `{name|${prefix}${d.name}}  {pct|${pct}%}\n{size|${U.formatBytes(d.rawSize)}}`;
                        },
                        rich: {
                            name: { color: theme.text, fontSize: isMobile ? 11 : 12, fontWeight: 700, fontFamily: 'Inter, PingFang SC, Microsoft YaHei, sans-serif', lineHeight: isMobile ? 16 : 20 },
                            pct: { color: theme.muted, fontSize: 11, fontWeight: 700, fontFamily: 'Inter, PingFang SC, Microsoft YaHei, sans-serif' },
                            size: { color: theme.text, fontSize: isMobile ? 13 : 16, fontWeight: 800, fontFamily: 'Inter, PingFang SC, Microsoft YaHei, sans-serif', lineHeight: isMobile ? 20 : 26 }
                        }
                    },
                    upperLabel: { show: false },
                    itemStyle: {
                        gapWidth: isMobile ? 4 : 6,
                        borderRadius: 8,
                        borderColor: theme.canvas
                    },
                    data: list.map((it, idx) => {
                        const t = tones[idx % tones.length];
                        const isSelected = activePath && it.path === activePath;
                        return {
                            name: it.name,
                            value: Math.max(it.size || 0, 1),
                            rawSize: it.size || 0,
                            path: it.path,
                            kind: it.kind,
                            itemStyle: {
                                color: isSelected ? t.selectedBg : t.bg,
                                borderColor: theme.canvas,
                                borderWidth: 1,
                                borderRadius: 8
                            }
                        };
                    })
                }]
            }, true);
        } else {
            const reversed = list.slice().reverse();
            const maxLen = isMobile ? 12 : 22;
            chart.setOption({
                tooltip: {
                    trigger: 'axis',
                    confine: true,
                    axisPointer: { type: 'shadow' },
                    backgroundColor: theme.tooltipBg,
                    borderColor: theme.tooltipBorder,
                    textStyle: { color: theme.text, fontSize: 12 },
                    formatter: params => {
                        const p = params && params[0];
                        if (!p) return '';
                        const d = p.data || {};
                        const pct = (((d.value || 0) / totalSum) * 100).toFixed(1);
                        return `<strong>${U.escapeHtml(d.fullName || p.name)}</strong><br/>占用：${U.formatBytes(d.value)} (${pct}%)`;
                    }
                },
                grid: { left: 10, right: isMobile ? 14 : 26, top: 8, bottom: 16, containLabel: true },
                xAxis: {
                    type: 'value',
                    splitLine: { lineStyle: { color: theme.grid, type: 'dashed' } },
                    axisLabel: { color: theme.muted, fontSize: 11, formatter: val => U.formatBytes(val) }
                },
                yAxis: {
                    type: 'category',
                    data: reversed.map(it => {
                        const prefix = it.kind === 'folder' ? '/' : '';
                        const shortName = it.name.length > maxLen ? it.name.slice(0, maxLen) + '...' : it.name;
                        return prefix + shortName;
                    }),
                    axisLine: { lineStyle: { color: theme.grid } },
                    axisLabel: { color: theme.text, fontSize: isMobile ? 11 : 12, fontFamily: 'ui-monospace, monospace' }
                },
                series: [{
                    type: 'bar',
                    barMaxWidth: 20,
                    data: reversed.map((it, idx) => {
                        const tone = tones[(reversed.length - 1 - idx) % tones.length];
                        const isSelected = activePath && it.path === activePath;
                        return {
                            value: it.size || 0,
                            fullName: it.name,
                            path: it.path,
                            kind: it.kind,
                            itemStyle: {
                                color: isSelected ? theme.accent : tone.accent,
                                borderRadius: [0, 5, 5, 0]
                            }
                        };
                    })
                }]
            }, true);
        }

        let clickTimer = null;
        let lastClickPath = null;
        let lastClickTime = 0;

        function handleItemClick(data) {
            if (!data || !data.path) return;
            const now = Date.now();
            const timeDiff = now - lastClickTime;
            const isSameTarget = lastClickPath === data.path;

            // 1. 若在 380ms 内连续点击同一个目录，或已连续点击同一个目标，立即触发双击下钻
            if (isSameTarget && timeDiff < 380) {
                if (clickTimer) {
                    clearTimeout(clickTimer);
                    clickTimer = null;
                }
                lastClickTime = 0;
                lastClickPath = null;
                if (typeof onDrillItem === 'function') {
                    onDrillItem(data);
                }
                return;
            }

            // 2. 记录本次点击目标与时间
            lastClickTime = now;
            lastClickPath = data.path;

            // 3. 延时 220ms 触发单击选中（留出双击识别窗口，避免单击立刻重绘图表打断双击手势）
            if (clickTimer) {
                clearTimeout(clickTimer);
            }
            clickTimer = setTimeout(() => {
                clickTimer = null;
                if (typeof onSelectItem === 'function') {
                    onSelectItem(data);
                }
            }, 220);
        }

        chart.on('click', params => {
            if (params && params.data) {
                handleItemClick(params.data);
            }
        });
        chart.on('dblclick', params => {
            if (clickTimer) {
                clearTimeout(clickTimer);
                clickTimer = null;
            }
            lastClickTime = 0;
            lastClickPath = null;
            if (params && params.data && typeof onDrillItem === 'function') {
                onDrillItem(params.data);
            }
        });
    }

    function renderTrendChart(domId, scans) {
        const chart = ensureChart(domId);
        if (!chart) return;
        const theme = getThemeColors();

        const completed = (scans || [])
            .filter(s => s.status === 'completed')
            .slice()
            .sort((a, b) => a.startedAt - b.startedAt);

        if (!completed.length) {
            chart.setOption({
                title: {
                    text: '暂无已完成的历史趋势数据',
                    left: 'center',
                    top: 'middle',
                    textStyle: { color: theme.muted, fontSize: 13, fontWeight: 'normal' }
                },
                xAxis: { show: false },
                yAxis: { show: false },
                series: []
            }, true);
            return;
        }

        const xLabels = completed.map(s =>
            new Date(s.startedAt).toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
        );

        chart.setOption({
            tooltip: {
                trigger: 'axis',
                confine: true,
                backgroundColor: theme.tooltipBg,
                borderColor: theme.tooltipBorder,
                textStyle: { color: theme.text, fontSize: 12 },
                formatter: params => {
                    const p = params && params[0];
                    if (!p) return '';
                    const rec = completed[p.dataIndex];
                    return `<strong>${p.axisValue}</strong><br/>实际占用：${U.formatBytes(rec.uniqueSize)}<br/>硬链接省：${U.formatBytes(rec.hardlinkSaved)}<br/>文件数：${rec.totalFiles.toLocaleString()}`;
                }
            },
            grid: { left: 14, right: 20, top: 20, bottom: 20, containLabel: true },
            xAxis: {
                type: 'category',
                boundaryGap: false,
                data: xLabels,
                axisLine: { lineStyle: { color: theme.grid } },
                axisLabel: { color: theme.muted, fontSize: 11 }
            },
            yAxis: {
                type: 'value',
                splitLine: { lineStyle: { color: theme.grid, type: 'dashed' } },
                axisLabel: { color: theme.muted, formatter: val => U.formatBytes(val) }
            },
            series: [{
                name: '实际占用',
                type: 'line',
                smooth: true,
                symbol: 'circle',
                symbolSize: 7,
                data: completed.map(s => s.uniqueSize),
                lineStyle: {
                    width: 3,
                    color: new echarts.graphic.LinearGradient(0, 0, 1, 0, [
                        { offset: 0, color: theme.accent },
                        { offset: 1, color: theme.teal }
                    ])
                },
                itemStyle: { color: theme.teal },
                areaStyle: {
                    color: new echarts.graphic.LinearGradient(0, 0, 0, 1, [
                        { offset: 0, color: 'rgba(59, 130, 246, 0.25)' },
                        { offset: 1, color: 'rgba(45, 212, 191, 0)' }
                    ])
                }
            }]
        }, true);
    }

    return {
        resizeAll,
        renderFolderChart,
        renderTrendChart
    };
})();
