(function() {
    const U = window.SpaceUtils;
    const API = window.SpaceAPI;
    const Charts = window.SpaceCharts;

    const PAGE_META = {
        overview: {
            kicker: 'STORAGE DISTRIBUTE',
            title: '存储资产分布',
            sub: () => isScanningSelectedRoot()
                ? '正在实时统计...'
                : (state.overviewData && state.overviewData.scan
                    ? `更新于 ${U.formatTimeMs(state.overviewData.scan.finishedAt || state.overviewData.scan.startedAt)}`
                    : '点击右侧开始首次扫描'),
            tag: () => ''
        },
        largeFiles: {
            kicker: 'LARGE FILES',
            title: '大文件',
            sub: () => '',
            tag: () => state.largeTotal ? `${state.largeTotal.toLocaleString()} 项` : ''
        },
        duplicates: {
            kicker: 'DUPLICATES',
            title: '重复文件',
            sub: () => '',
            tag: () => state.dupReport && state.dupReport.groupCount
                ? `${state.dupReport.groupCount} 组`
                : ''
        },
        coldFiles: {
            kicker: 'COLD DATA',
            title: '冷数据',
            sub: () => '',
            tag: () => state.coldTotal ? `${state.coldTotal.toLocaleString()} 项` : ''
        },
        history: {
            kicker: 'HISTORY',
            title: '历史记录',
            sub: () => '',
            tag: () => !state.showLinks && state.scansList.length ? `${state.scansList.length} 条` : ''
        },
        settings: {
            kicker: 'SETTINGS',
            title: '设置',
            sub: () => '',
            tag: () => ''
        }
    };

    const state = {
        view: 'overview',
        theme: localStorage.getItem('spacemap_theme') || 'auto',
        env: null,
        rootsData: null,
        selectedRootPath: localStorage.getItem('spacemap_selected_root') || '',
        currentScanId: null,
        snapshotSeq: 0,
        loadedLargeScanId: null,
        loadedColdScanId: null,
        overviewData: null,
        scansList: [],
        showLinks: false,
        writable: false,

        // 柱状图 / 树图与节点检查器联动状态
        chartMode: 'bar',
        topLimit: 20,
        explorerPath: '',
        explorerChildren: null,
        inspectedNode: null,       // 当前选中的目录或文件（树图点击选中某子目录时联动右侧展示其子项）
        inspectorChildren: null,
        inspectorSelected: new Set(),

        // 大文件
        largePage: 1,
        largeTotal: 0,
        largeItems: [],
        largeSelected: new Set(),

        // 重复文件
        dupReport: null,
        dupSelected: new Set(),
        dupPollTimer: null,
        wasDupScanning: false,
        dupLiveSnap: null,
        dupOperation: null,
        dupPage: 0,
        linkJob: null,
        linkStarting: false,

        // 冷数据
        coldPage: 1,
        coldTotal: 0,
        coldItems: [],
        coldSelected: new Set(),

        eventSource: null,
        scanPollTimer: null,
        lastSseAt: 0,
        wasScanning: false,
        scanningRootPath: null,
        liveScanSnap: null
    };

    document.addEventListener('DOMContentLoaded', async () => {
        if (API.dsmOrigin) {
            document.getElementById('app').classList.add('hidden');
            try {
                if (location.protocol !== 'http:' || location.port !== '5000') throw new Error('DSM origin');
                const env = await API.env({signal: AbortSignal.timeout(8000)});
                if (env?.platform !== 'dsm') throw new Error('DSM service');
                state.env = env;
                document.getElementById('app').classList.remove('hidden');
            } catch (_) {
                document.getElementById('dsmDirect').href = API.dsmOrigin + '/';
                document.getElementById('dsmRetry').onclick = () => location.reload();
                document.getElementById('dsmUnavailable').classList.remove('hidden');
                return;
            }
        }
        U.mountIcons();
        initTheme();
        bindGlobalEvents();
        API.setUnauthorizedHandler(showLoginModal);
        await checkAuthAndBoot();
    });

    function initTheme() {
        applyTheme(state.theme);
        const media = window.matchMedia('(prefers-color-scheme: dark)');
        if (media && media.addEventListener) {
            media.addEventListener('change', () => {
                if (state.theme === 'auto') applyTheme('auto');
            });
        }
    }

    function applyTheme(choice) {
        state.theme = choice || 'auto';
        localStorage.setItem('spacemap_theme', state.theme);
        const isDark = state.theme === 'dark' ||
            (state.theme === 'auto' && window.matchMedia('(prefers-color-scheme: dark)').matches);
        document.documentElement.setAttribute('data-theme', isDark ? 'dark' : 'light');

        document.querySelectorAll('.theme-btn').forEach(btn => {
            btn.classList.toggle('active', btn.dataset.themeChoice === state.theme);
        });
        reRenderCharts();
    }

    function reRenderCharts() {
        if (state.explorerChildren) {
            renderExplorerChart();
        }
        if (state.scansList.length) {
            Charts.renderTrendChart('historyTrendChart', state.scansList);
        }
    }

    function updatePageHeader() {
        dupEl('exportCsvBtn').parentElement.classList.toggle('hidden', state.view === 'history' && state.showLinks);
        const meta = PAGE_META[state.view] || PAGE_META.overview;
        const kickerEl = document.getElementById('pageHeroKicker');
        const titleEl = document.getElementById('pageHeroTitle');
        const subEl = document.getElementById('pageHeroSub');
        const tagEl = document.getElementById('pageHeroTag');
        const titleText = meta.title || '';
        const subText = meta.sub() || '';
        const tagText = meta.tag() || '';

        if (kickerEl) kickerEl.textContent = meta.kicker || 'SPACEMAP';
        titleEl.textContent = titleText;
        titleEl.classList.toggle('hidden', !titleText);
        subEl.textContent = subText;
        subEl.classList.toggle('hidden', !subText);
        tagEl.textContent = tagText;
        tagEl.classList.toggle('hidden', !tagText);
    }

    async function checkAuthAndBoot() {
        try {
            const env = state.env || await API.env();
            state.env = env;
            document.getElementById('appVersionBadge').textContent = 'v' + (env.version || '2.1.0');
            document.getElementById('platformBadge').textContent = env.platformLabel || 'NAS 环境';
        } catch (_) {}

        try {
            const auth = await API.authStatus();
            if (auth.hasPassword) {
                document.getElementById('logoutBtn').classList.remove('hidden');
            }
            if (auth.hasPassword && !auth.authenticated) {
                showLoginModal();
                return;
            }
        } catch (err) {
            U.toast('检查服务状态失败: ' + err.message, 'error');
        }
        await bootAppData();
    }

    function showLoginModal() {
        document.getElementById('loginModal').classList.remove('hidden');
        setTimeout(() => document.getElementById('loginPasswordInput')?.focus(), 50);
    }

    async function bootAppData() {
        await loadRoots();
        await loadSchedule();
        await refreshScansAndView();
        loadUpdateStatus(true).catch(() => {});
        syncScanStatusOnce().catch(() => {});
        syncDuplicateStatusOnce().catch(() => {});
        connectSSE();
    }

    async function loadRoots() {
        const prevSignature = ((state.rootsData && state.rootsData.authorized) || [])
            .map(r => `${r.path}:${r.writable ? 1 : 0}`)
            .join('|');
        const data = await API.getRoots();
        state.rootsData = data;

        const authRoots = data.authorized || [];
        const nextSignature = authRoots.map(r => `${r.path}:${r.writable ? 1 : 0}`).join('|');
        const select = document.getElementById('rootSelect');
        if (!authRoots.length) {
            select.innerHTML = '<option value="">尚未配置扫描路径</option>';
            state.selectedRootPath = '';
        } else {
            if (!authRoots.some(r => r.path === state.selectedRootPath)) {
                state.selectedRootPath = authRoots[0].path;
                localStorage.setItem('spacemap_selected_root', state.selectedRootPath);
            }
            const nameCounts = {};
            authRoots.forEach(r => { nameCounts[r.name] = (nameCounts[r.name] || 0) + 1; });
            select.innerHTML = authRoots.map(r => {
                const label = nameCounts[r.name] > 1 ? `${r.name} (${r.path})` : r.name;
                return `<option value="${U.escapeHtml(r.path)}" title="${U.escapeHtml(r.path)}">${U.escapeHtml(label)}</option>`;
            }).join('');
            select.value = state.selectedRootPath;
            select.title = state.selectedRootPath;
        }
        updateWritableBadge();
        renderRootChipsAndSheet();
        renderSettingsRoots();
        return prevSignature !== nextSignature;
    }

    async function selectRootPath(nextPath) {
        if (!nextPath || nextPath === state.selectedRootPath) {
            const sheet = document.getElementById('volumeSheetModal');
            if (sheet) sheet.classList.add('hidden');
            return;
        }
        state.selectedRootPath = nextPath;
        localStorage.setItem('spacemap_selected_root', nextPath);
        const select = document.getElementById('rootSelect');
        if (select) select.value = nextPath;
        updateWritableBadge();
        renderRootChipsAndSheet();
        const sheet = document.getElementById('volumeSheetModal');
        if (sheet) sheet.classList.add('hidden');
        await refreshScansAndView();
    }

    function renderRootChipsAndSheet() {
        const chipsBar = document.getElementById('rootChipsBar');
        const sheetList = document.getElementById('volumeSheetList');
        const platEl = document.getElementById('railPlatformLabel');
        const sumEl = document.getElementById('railRootsSummary');
        const authRoots = (state.rootsData && state.rootsData.authorized) || [];
        const writableCount = authRoots.filter(r => r.writable).length;

        if (platEl && state.rootsData) {
            platEl.textContent = state.rootsData.platformLabel || 'NAS 环境';
        }
        if (sumEl) {
            sumEl.textContent = authRoots.length
                ? `${authRoots.length} 个存储卷 · ${writableCount} 可读写`
                : '尚未授权目录';
        }

        const nameCounts = {};
        authRoots.forEach(r => { nameCounts[r.name] = (nameCounts[r.name] || 0) + 1; });

        if (chipsBar) {
            if (!authRoots.length) {
                chipsBar.innerHTML = `<button class="vol-chip-more">+ 前往设置添加扫描目录</button>`;
                chipsBar.querySelector('button').onclick = () => switchView('settings');
            } else {
                const chips = authRoots.map(r => {
                    const label = nameCounts[r.name] > 1 ? `${r.name} (${r.path})` : r.name;
                    const active = r.path === state.selectedRootPath ? 'active' : '';
                    return `<button class="vol-chip ${active}" data-vol-path="${U.escapeHtml(r.path)}" title="${U.escapeHtml(r.path)}">${U.escapeHtml(label)}</button>`;
                }).join('');
                chipsBar.innerHTML = chips + `<button id="openVolSheetBtn" class="vol-chip-more">全部存储卷 ▾</button>`;

                chipsBar.querySelectorAll('[data-vol-path]').forEach(btn => {
                    btn.onclick = () => selectRootPath(btn.dataset.volPath);
                });
                const moreBtn = document.getElementById('openVolSheetBtn');
                if (moreBtn) {
                    moreBtn.onclick = () => document.getElementById('volumeSheetModal')?.classList.remove('hidden');
                }
            }
        }

        if (sheetList) {
            if (!authRoots.length) {
                sheetList.innerHTML = '<div style="padding:20px;text-align:center;color:var(--ink-muted);font-size:13px;">暂无已授权存储卷</div>';
            } else {
                sheetList.innerHTML = authRoots.map(r => {
                    const active = r.path === state.selectedRootPath;
                    const dotCls = r.writable ? 'ok' : 'warn';
                    const permTxt = r.writable ? '可读写' : '只读';
                    return `
                        <button class="sheet-item ${active ? 'active' : ''}" data-sheet-path="${U.escapeHtml(r.path)}">
                            <div style="min-width:0;flex:1;">
                                <div class="si-name"><span class="rw-dot ${dotCls}"></span><span>${U.escapeHtml(r.name)}</span></div>
                                <div class="si-path">${U.escapeHtml(r.path)} · ${permTxt}</div>
                            </div>
                            <span class="si-check">${active ? '✓' : ''}</span>
                        </button>`;
                }).join('');
                sheetList.querySelectorAll('[data-sheet-path]').forEach(btn => {
                    btn.onclick = () => selectRootPath(btn.dataset.sheetPath);
                });
            }
        }
    }

    let lastFocusSyncAt = 0;
    async function syncRootsOnFocus(manual = false) {
        const now = Date.now();
        if (!manual && now - lastFocusSyncAt < 3000) return;
        lastFocusSyncAt = now;
        try {
            const changed = await loadRoots();
            if (changed) {
                await refreshScansAndView();
                U.toast('已同步最新授权目录列表', 'ok');
            } else if (manual) {
                U.toast('授权目录已是最新', 'info');
            }
        } catch (err) {
            if (manual) U.toast('刷新目录失败: ' + err.message, 'error');
        }
    }

    function updateWritableBadge() {
        const badge = document.getElementById('rwStatusBadge');
        const dot = document.getElementById('rwDot');
        const select = document.getElementById('rootSelect');
        const roots = (state.rootsData && state.rootsData.authorized) || [];
        const current = roots.find(r => r.path === state.selectedRootPath);
        if (select) select.title = state.selectedRootPath || '';
        if (!current) {
            badge.textContent = '未选择';
            badge.className = 'rw-pill';
            dot.className = 'rw-dot';
            dot.title = '未选择目录';
            state.writable = false;
            return;
        }
        state.writable = !!current.writable;
        if (state.writable) {
            badge.textContent = '读写';
            badge.className = 'rw-pill ok';
            dot.className = 'rw-dot ok';
            dot.title = `${current.path}（可读写）`;
        } else {
            badge.textContent = '只读';
            badge.className = 'rw-pill warn';
            dot.className = 'rw-dot warn';
            dot.title = `${current.path}（只读）`;
        }
    }

    async function refreshScansAndView() {
        const seq = ++state.snapshotSeq;
        if (state.view === 'history' && state.showLinks) loadLinkHistory();
        if (state.overviewData?.scan.rootPath !== state.selectedRootPath) {
            state.currentScanId = null;
            state.overviewData = null;
            state.scansList = [];
            state.largeTotal = state.coldTotal = 0;
            state.explorerChildren = null;
            resetDuplicateReport();
            toggleEmptyState(true, '正在读取扫描记录…');
            updatePageHeader();
        }
        if (!state.selectedRootPath) {
            state.scansList = [];
            state.currentScanId = null;
            renderHistoryTable();
            state.overviewData = null;
            const platform = state.rootsData && state.rootsData.platform;
            let tip = '尚未发现可扫描目录，请前往「设置」添加或授权扫描路径。';
            if (platform === 'fnos') {
                tip = '尚未检测到授权目录，请打开飞牛「应用中心 → SpaceMap 存储分析 → 应用设置 → 访问权限」添加允许访问的文件夹，保存后刷新即可。';
            } else if (platform === 'dsm') {
                tip = '请在群晖「控制面板 → 共享文件夹 → 编辑 → 权限 → 系统内部用户」为 SpaceMap 授予读取权限，然后刷新。';
            } else if (platform === 'ugos') {
                tip = '尚未检测到扫描目录，请在绿联「应用中心 → SpaceMap 存储分析 → 应用设置（或应用配置）」中点击添加「扫描文件夹」或授权可访问文件夹，保存并重启应用后刷新即可。';
            }
            toggleEmptyState(true, tip);
            updatePageHeader();
            return;
        }

        const scans = await API.listScans(state.selectedRootPath, 50);
        if (seq !== state.snapshotSeq) return;
        state.scansList = scans || [];

        const latestWithDetails = state.scansList.find(s => (s.status === 'completed' || s.status === 'partial') && s.hasDetails);
        if (!latestWithDetails) {
            state.currentScanId = null;
            state.largeTotal = state.coldTotal = 0;
            resetDuplicateReport();
            renderHistoryTable();
            Charts.renderTrendChart('historyTrendChart', state.scansList);
            state.overviewData = null;
            toggleEmptyState(true, `路径「${state.selectedRootPath}」尚无完整扫描快照，点击右上角「立即扫描」开始分析。`);
            updatePageHeader();
            return;
        }

        await loadScanSnapshot(latestWithDetails.id);
    }

    function isScanningSelectedRoot() {
        return Boolean(
            state.wasScanning &&
            state.liveScanSnap &&
            state.liveScanSnap.running &&
            state.selectedRootPath &&
            state.liveScanSnap.rootPath === state.selectedRootPath
        );
    }

    function updateScanWarningBanner() {
        const warnBanner = document.getElementById('scanWarningBanner');
        const warnText = document.getElementById('scanWarningText');
        if (!warnBanner || !warnText) return;
        const scan = state.overviewData && state.overviewData.scan;
        const isScanningCurrent = isScanningSelectedRoot() || (
            state.wasScanning &&
            (!state.scanningRootPath || (scan && scan.rootPath === state.scanningRootPath) || state.scanningRootPath === state.selectedRootPath)
        );
        const msg = scan && scan.errorMsg ? String(scan.errorMsg).trim() : '';
        if (!isScanningCurrent && msg && (scan.status === 'completed' || scan.status === 'partial')) {
            warnText.textContent = msg;
            warnBanner.classList.remove('hidden');
        } else {
            warnText.textContent = '';
            warnBanner.classList.add('hidden');
        }
    }

    async function loadScanSnapshot(scanID) {
        const seq = ++state.snapshotSeq;
        const ov = await API.scanOverview(scanID);
        if (seq !== state.snapshotSeq) return;
        state.currentScanId = scanID;
        state.loadedLargeScanId = null;
        state.loadedColdScanId = null;
        state.largeTotal = state.coldTotal = 0;
        renderHistoryTable();
        toggleEmptyState(false);

        state.overviewData = ov;
        state.writable = !!ov.writable;
        state.explorerPath = ov.scan.rootPath;
        state.inspectedNode = null;
        state.inspectorSelected.clear();
        document.getElementById('inspectorList').replaceChildren();
        state.largeSelected.clear();
        state.coldSelected.clear();
        resetDuplicateReport();

        renderOverviewKPIAndSegments();

        updateScanWarningBanner();

        // 直接复用 overview 已返回的顶层目录与直接文件渲染树图，避免重复查根目录 children
        const rootFolders = ov.topFolders || [];
        const rootFiles = ov.directFiles || [];
        const rootData = {
            path: ov.scan.rootPath,
            rootPath: ov.scan.rootPath,
            currentSize: ov.scan.totalSize,
            folders: rootFolders,
            files: rootFiles
        };
        state.explorerChildren = rootData;
        renderBreadcrumbs(ov.scan.rootPath, ov.scan.rootPath);

        if (rootFolders.length > 0) {
            state.inspectedNode = rootFolders[0];
            renderExplorerChart();
            // 右侧节点检查器异步加载，不阻塞主视图切换
            inspectFolderNode(rootFolders[0], false).catch(() => {});
        } else {
            state.inspectorChildren = rootData;
            renderInspectorPanel(ov.scan.rootPath, ov.scan.totalSize, rootFolders, rootFiles, false);
            renderExplorerChart();
        }

        Charts.renderTrendChart('historyTrendChart', state.scansList);
        updatePageHeader();

        // 大文件与冷数据按需加载：仅当前正停留在对应标签页时立即拉取
        if (state.view === 'largeFiles') {
            await loadLargeFiles(1);
        } else if (state.view === 'coldFiles') {
            await loadColdFiles(1);
        } else if (state.view === 'duplicates') {
            syncDuplicateStatusOnce().catch(() => {});
        }
    }

    function toggleEmptyState(showEmpty, desc = '') {
        const hero = document.getElementById('emptyStateHero');
        const container = document.querySelector('.view-container');
        if (showEmpty) {
            const warnBanner = document.getElementById('scanWarningBanner');
            const warnText = document.getElementById('scanWarningText');
            if (warnBanner) warnBanner.classList.add('hidden');
            if (warnText) warnText.textContent = '';
            if (desc) document.getElementById('emptyStateDesc').textContent = desc;
            hero.classList.remove('hidden');
            if (state.view === 'settings' || state.view === 'history') {
                hero.classList.add('hidden');
                container.classList.remove('hidden');
            } else {
                container.classList.add('hidden');
            }
        } else {
            hero.classList.add('hidden');
            container.classList.remove('hidden');
        }
    }

    function renderHeroDonut() {
        const svgHost = document.getElementById('heroDonutSvg');
        const pctEl = document.getElementById('heroDonutPct');
        const nameEl = document.getElementById('heroDonutName');
        if (!svgHost || !pctEl || !nameEl) return;

        let pct = 0;
        let label = '-';

        if (isScanningSelectedRoot() && state.liveScanSnap) {
            const stats = (state.liveScanSnap.typeStats || []).filter(s => s.size > 0);
            const total = stats.reduce((sum, s) => sum + s.size, 0);
            if (stats.length && total > 0) {
                pct = (stats[0].size / total) * 100;
                label = U.typeLabel(stats[0].type);
            }
        } else {
            const ov = state.overviewData;
            const topFolders = (ov && ov.topFolders) || [];
            const directFiles = (ov && ov.directFiles) || [];
            const topItems = [...topFolders, ...directFiles].sort((a, b) => (b.size || 0) - (a.size || 0));
            const total = topItems.reduce((sum, it) => sum + (it.size || 0), 0);
            if (topItems.length && total > 0) {
                pct = ((topItems[0].size || 0) / total) * 100;
                label = (topItems[0].folderCount !== undefined ? '/' : '') + (topItems[0].name || '-');
            }
        }

        const r = 48;
        const c = 2 * Math.PI * r;
        const clamped = Math.max(0, Math.min(99.5, pct));
        const dash = ((c * clamped) / 100).toFixed(1);
        svgHost.innerHTML = `
            <svg width="100%" height="100%" viewBox="0 0 120 120" style="transform:rotate(-90deg)">
                <defs>
                    <linearGradient id="neonArcLive" x1="0" y1="0" x2="1" y2="1">
                        <stop offset="0%" stop-color="#c6ff4d"/>
                        <stop offset="100%" stop-color="#65d400"/>
                    </linearGradient>
                </defs>
                <circle cx="60" cy="60" r="${r}" stroke="var(--surface-pill)" stroke-width="14" fill="none"/>
                <circle cx="60" cy="60" r="${r}" stroke="url(#neonArcLive)" stroke-width="14" stroke-linecap="round"
                    stroke-dasharray="${dash} ${c.toFixed(1)}" fill="none"/>
            </svg>`;
        pctEl.textContent = pct > 0 ? `${pct.toFixed(1)}%` : '0%';
        nameEl.textContent = label;
        nameEl.title = label;
    }

    function renderOverviewKPIAndSegments() {
        const savedSubEl = document.getElementById('kpiSavedSub');
        const savedWrapEl = document.getElementById('kpiSavedWrap');
        const logicalSubEl = document.getElementById('kpiHardlinkSub');
        const heroVolLabelEl = document.getElementById('heroVolSubLabel');
        const authRoots = (state.rootsData && state.rootsData.authorized) || [];
        const curRootObj = authRoots.find(r => r.path === state.selectedRootPath);
        const curRootName = curRootObj ? curRootObj.name : (state.selectedRootPath || '');

        if (isScanningSelectedRoot()) {
            const live = state.liveScanSnap;
            const liveFiles = Number(live.scannedFiles) || 0;
            const liveFolders = Number(live.scannedFolders) || 0;
            const liveUnique = Number(live.uniqueSize) || 0;
            const liveLogical = Number(live.scannedSize) || 0;
            const liveSaved = Number(live.hardlinkSaved) || 0;
            const liveLargest = Number(live.largestFileSize) || 0;
            const liveAvg = liveFiles > 0 ? liveUnique / liveFiles : 0;

            if (heroVolLabelEl) heroVolLabelEl.textContent = curRootName ? `${curRootName} 实时扫描中` : '实时扫描中';
            document.getElementById('kpiUniqueSize').textContent = U.formatBytes(liveUnique);
            if (logicalSubEl) {
                const showLogical = liveLogical !== liveUnique && liveLogical > 0;
                logicalSubEl.textContent = showLogical ? `逻辑 ${U.formatBytes(liveLogical)}` : '';
                logicalSubEl.classList.toggle('hidden', !showLogical);
            }
            document.getElementById('kpiHardlinkSaved').textContent = U.formatBytes(liveSaved);
            if (savedWrapEl) savedWrapEl.classList.toggle('hidden', liveSaved <= 0);
            if (savedSubEl) savedSubEl.textContent = liveSaved > 0 ? '已去重' : '';
            document.getElementById('kpiTotalFiles').textContent = liveFiles.toLocaleString();
            document.getElementById('kpiFoldersSub').textContent = `${liveFolders.toLocaleString()} 目录`;
            document.getElementById('kpiLargestFile').textContent = U.formatBytes(liveLargest);
            document.getElementById('kpiLargestSub').textContent = liveFiles > 0 ? `均占 ${U.formatBytes(liveAvg)}` : '';
            document.getElementById('kpiDeltaVal').textContent = '扫描中';
            document.getElementById('kpiScanTimeSub').textContent = U.formatDuration(Number(live.elapsedMs) || 0);

            renderTypeSegmentBar(live.typeStats || []);
            renderHeroDonut();
            return;
        }

        const ov = state.overviewData;
        if (!ov || !ov.scan) return;
        const sc = ov.scan;
        const prev = ov.previousScan;

        if (heroVolLabelEl) heroVolLabelEl.textContent = curRootName ? `${curRootName} 已用物理空间` : '已用物理空间';
        document.getElementById('kpiUniqueSize').textContent = U.formatBytes(sc.uniqueSize);
        if (logicalSubEl) {
            const showLogical = sc.totalSize !== sc.uniqueSize && sc.totalSize > 0;
            logicalSubEl.textContent = showLogical ? `逻辑 ${U.formatBytes(sc.totalSize)}` : '';
            logicalSubEl.classList.toggle('hidden', !showLogical);
        }
        document.getElementById('kpiHardlinkSaved').textContent = U.formatBytes(sc.hardlinkSaved || 0);
        if (savedWrapEl) savedWrapEl.classList.toggle('hidden', (sc.hardlinkSaved || 0) <= 0);
        if (savedSubEl) savedSubEl.textContent = (sc.hardlinkSaved || 0) > 0 ? '已去重' : '';
        document.getElementById('kpiTotalFiles').textContent = (sc.totalFiles || 0).toLocaleString();
        document.getElementById('kpiFoldersSub').textContent = `${(sc.totalFolders || 0).toLocaleString()} 目录`;
        document.getElementById('kpiLargestFile').textContent = U.formatBytes(ov.largestFileSize || 0);
        const avgSize = sc.totalFiles > 0 ? sc.uniqueSize / sc.totalFiles : 0;
        document.getElementById('kpiLargestSub').textContent = sc.totalFiles > 0 ? `均占 ${U.formatBytes(avgSize)}` : '';

        const deltaValEl = document.getElementById('kpiDeltaVal');
        if (prev && prev.uniqueSize > 0) {
            const diff = sc.uniqueSize - prev.uniqueSize;
            const pct = (diff / prev.uniqueSize) * 100;
            const sign = pct > 0 ? '+' : '';
            deltaValEl.textContent = `${sign}${pct.toFixed(1)}%`;
            document.getElementById('kpiScanTimeSub').textContent = `${diff >= 0 ? '+' : '-'}${U.formatBytes(Math.abs(diff))}`;
        } else {
            deltaValEl.textContent = '基准';
            document.getElementById('kpiScanTimeSub').textContent = '';
        }

        renderTypeSegmentBar(ov.typeStats || []);
        renderHeroDonut();
    }

    function renderTypeSegmentBar(typeStats) {
        const bar = document.getElementById('typeSegmentBar');
        const readout = document.getElementById('typeSegmentReadout');
        const valid = (typeStats || []).filter(s => s.size > 0);
        const total = valid.reduce((sum, s) => sum + s.size, 0);

        if (!valid.length || total <= 0) {
            bar.innerHTML = '';
            readout.textContent = isScanningSelectedRoot() ? '实时统计中...' : '暂无文件';
            return;
        }

        const topStat = valid[0];
        const topPct = ((topStat.size / total) * 100).toFixed(1);
        readout.textContent = `${U.typeLabel(topStat.type)} ${topPct}% · ${U.formatBytes(topStat.size)}`;

        bar.innerHTML = valid.map(s => {
            const pct = Math.max(0.8, (s.size / total) * 100);
            const tip = `${U.typeLabel(s.type)} · ${U.formatBytes(s.size)} (${((s.size / total) * 100).toFixed(1)}%) · ${s.count.toLocaleString()} 个文件`;
            return `<div class="seg-slice" data-seg-tip="${U.escapeHtml(tip)}" style="width:${pct.toFixed(2)}%;background:${U.typeColor(s.type)}"></div>`;
        }).join('');

        bar.querySelectorAll('.seg-slice').forEach(el => {
            el.onmouseenter = () => { readout.textContent = el.dataset.segTip; };
        });
    }

    // =========================================================================
    // 空间总览双栏核心：左侧树图/排行 + 右侧实时节点检查器（Node Inspector）
    // =========================================================================
    let isLoadingExplorerDir = false;
    async function loadExplorerDir(dirPath) {
        if (!state.currentScanId || !dirPath) return;
        if (isLoadingExplorerDir) return;
        isLoadingExplorerDir = true;
        try {
            const seq = state.snapshotSeq;
            const data = await API.scanChildren(state.currentScanId, dirPath, 200);
            if (seq !== state.snapshotSeq) return;
            state.explorerChildren = data;
            state.explorerPath = data.path;
            state.inspectorSelected.clear();

            renderBreadcrumbs(data.rootPath, data.path);

            const folders = data.folders || [];
            if (folders.length > 0) {
                // 默认选中最大子目录在右侧展示其内容，实现即看即联动
                await inspectFolderNode(folders[0], false);
            } else {
                state.inspectedNode = null;
                state.inspectorChildren = data;
                renderInspectorPanel(data.path, data.currentSize, data.folders || [], data.files || [], false);
            }
            renderExplorerChart();
        } catch (err) {
            U.toast(err.message || '加载目录失败', 'error');
        } finally {
            isLoadingExplorerDir = false;
        }
    }

    async function inspectFolderNode(folderItem, rerenderChart = true) {
        if (!folderItem || !folderItem.path || !state.currentScanId) return;
        state.inspectedNode = folderItem;
        state.inspectorSelected.clear();
        if (rerenderChart) {
            if (state.chartMode === 'bar') {
                // 保留原节点，使首次点击后的双击仍然指向同一行。
                document.querySelectorAll('#overviewBarList .bar-row').forEach(row => {
                    row.classList.toggle('selected', row.dataset.folderPath === folderItem.path);
                });
            } else {
                renderExplorerChart();
            }
        }
        const seq = state.snapshotSeq;
        const list = document.getElementById('inspectorList');
        list.textContent = '正在读取目录…';
        document.getElementById('inspectorTitle').textContent = folderItem.path;
        document.getElementById('inspectorSize').textContent = U.formatBytes(folderItem.size);
        updateBulkBtn('inspectorBulkDeleteBtn', state.inspectorSelected);
        syncSelectAll(list);
        for (const id of ['inspectorDrillBtn', 'inspectorCopySmbBtn', 'inspectorOpenFileMgrBtn']) {
            document.getElementById(id).classList.add('hidden');
        }
        let sub;
        try {
            sub = await API.scanChildren(state.currentScanId, folderItem.path, 200);
        } catch (err) {
            if (seq === state.snapshotSeq && state.inspectedNode === folderItem) {
                list.textContent = err.message || '读取目录失败';
            }
            return;
        }
        if (seq !== state.snapshotSeq || state.inspectedNode !== folderItem) return;
        state.inspectorChildren = sub;
        renderInspectorPanel(folderItem.path, folderItem.size, sub.folders || [], sub.files || [], true);
    }

    function parentDirPath(p) {
        if (!p) return '';
        const clean = p.replace(/\/+$/, '');
        const idx = clean.lastIndexOf('/');
        return idx > 0 ? clean.slice(0, idx) : clean;
    }

    function buildSmbPaths(absPath) {
        if (!absPath) return null;
        const clean = absPath.replace(/\/+$/, '') || '/';
        const host = window.location.hostname || 'localhost';

        const candidates = [];
        const roots = state.rootsData || {};
        [...(roots.authorized || []), ...(roots.discovered || []), ...(roots.saved || [])].forEach(r => {
            if (r && r.path) candidates.push({ path: r.path.replace(/\/+$/, ''), name: r.name || '' });
        });
        if (state.overviewData && state.overviewData.scan && state.overviewData.scan.rootPath) {
            const rp = state.overviewData.scan.rootPath.replace(/\/+$/, '');
            if (!candidates.some(c => c.path === rp)) {
                candidates.push({ path: rp, name: rp.split('/').filter(Boolean).pop() || rp });
            }
        }

        let matched = null;
        for (const c of candidates) {
            if (!c.path) continue;
            if (clean === c.path || clean.startsWith(c.path + '/')) {
                if (!matched || c.path.length > matched.path.length) {
                    matched = c;
                }
            }
        }

        let shareName = '';
        let rel = '';
        if (matched) {
            shareName = matched.name || matched.path.split('/').filter(Boolean).pop() || '';
            rel = clean.slice(matched.path.length).replace(/^\/+/, '');
        } else {
            const qnapM = clean.match(/^\/share\/(?:[^/]+_DATA\/)?([^/]+)(?:\/(.*))?$/);
            const fnosM = clean.match(/^\/vol\d+\/\d+\/([^/]+)(?:\/(.*))?$/);
            const ugosSharedM = clean.match(/\/shared\/volume\d+\/([^/]+)(?:\/(.*))?$/);
            const ugosM = clean.match(/^\/volume\d+\/([^/]+)(?:\/(.*))?$/);
            if (qnapM) {
                shareName = qnapM[1];
                rel = qnapM[2] || '';
            } else if (fnosM) {
                shareName = fnosM[1];
                rel = fnosM[2] || '';
            } else if (ugosSharedM) {
                shareName = ugosSharedM[1];
                rel = ugosSharedM[2] || '';
            } else if (ugosM) {
                shareName = ugosM[1];
                rel = ugosM[2] || '';
            } else {
                const segs = clean.split('/').filter(Boolean);
                shareName = segs[0] || '';
                rel = segs.slice(1).join('/');
            }
        }

        if (!shareName) return null;
        const win = `\\\\${host}\\${shareName}` + (rel ? `\\${rel.replace(/\//g, '\\')}` : '');
        const mac = `smb://${host}/${shareName}` + (rel ? `/${rel}` : '');
        const isMac = /Mac|iPhone|iPad/i.test(navigator.platform || navigator.userAgent || '');
        return { win, mac, preferred: isMac ? mac : win };
    }

    async function copySmbPath(absPath, mode = 'preferred') {
        const smb = buildSmbPaths(absPath);
        if (!smb) {
            U.toast('无法解析 SMB 路径', 'error');
            return;
        }
        const text = smb[mode] || smb.preferred;
        const ok = await U.copyText(text);
        if (ok) {
            U.toast(`已复制 SMB 路径：${text}`, 'ok');
        } else {
            U.toast(`复制失败，请手动复制：${text}`, 'info');
        }
    }

    async function openInUGOSFileManager(absPath) {
        if (!absPath) return;
        const bridge = window.UGOSBridge;
        if (bridge && typeof bridge.openFileManager === 'function') {
            const opened = await bridge.openFileManager(absPath);
            if (opened) {
                U.toast('已在绿联文件管理中打开目录', 'ok');
                return;
            }
        }
        const smb = buildSmbPaths(absPath);
        if (smb) {
            const ok = await U.copyText(smb.preferred);
            U.toast(ok ? `无法直接唤起桌面文件管理，已复制 SMB 路径：${smb.preferred}` : '请在绿联桌面客户端或网页内嵌窗口中打开，或手动复制 SMB 路径访问', 'info');
        } else {
            U.toast('请在绿联桌面客户端或网页内嵌窗口中使用此功能', 'info');
        }
    }

    function renderInspectorPanel(targetPath, targetSize, folders, files, canDrill) {
        document.getElementById('inspectorTitle').textContent = targetPath || '-';
        document.getElementById('inspectorSize').textContent = U.formatBytes(targetSize || 0);

        const isUGOS = state.rootsData && state.rootsData.platform === 'ugos';
        const openFmBtn = document.getElementById('inspectorOpenFileMgrBtn');
        if (openFmBtn) {
            if (isUGOS && targetPath) {
                openFmBtn.classList.remove('hidden');
                openFmBtn.onclick = () => openInUGOSFileManager(targetPath);
            } else {
                openFmBtn.classList.add('hidden');
                openFmBtn.onclick = null;
            }
        }

        const copySmbBtn = document.getElementById('inspectorCopySmbBtn');
        if (targetPath && buildSmbPaths(targetPath)) {
            copySmbBtn.classList.remove('hidden');
            copySmbBtn.onclick = () => copySmbPath(targetPath);
        } else {
            copySmbBtn.classList.add('hidden');
            copySmbBtn.onclick = null;
        }

        const drillBtn = document.getElementById('inspectorDrillBtn');
        if (canDrill && targetPath && targetPath !== state.explorerPath) {
            drillBtn.classList.remove('hidden');
            drillBtn.onclick = () => loadExplorerDir(targetPath);
        } else {
            drillBtn.classList.add('hidden');
            drillBtn.onclick = null;
        }

        const listEl = document.getElementById('inspectorList');
        const baseSize = Math.max(targetSize || 0, 1);
        const rows = [
            ...(folders || []).map(f => ({ ...f, kind: 'folder' })),
            ...(files || []).map(f => ({ ...f, kind: 'file' }))
        ].sort((a, b) => b.size - a.size);

        updateBulkBtn('inspectorBulkDeleteBtn', state.inspectorSelected);
        listEl.scrollTop = 0;

        if (!rows.length) {
            listEl.innerHTML = '<div style="padding:36px 12px;text-align:center;color:var(--ink-muted);font-size:12px;">该目录为空</div>';
            syncSelectAll(listEl);
            return;
        }

        listEl.innerHTML = rows.slice(0, 80).map(r => {
            const isDir = r.kind === 'folder';
            const pct = (((r.size || 0) / baseSize) * 100).toFixed(1);
            const checked = state.inspectorSelected.has(r.path);
            const metaText = isDir
                ? `${r.folderCount || 0} 目录 · ${r.fileCount || 0} 文件 · ${pct}%`
                : `${U.typeLabel(r.type)} · ${pct}%`;
            const delDisabled = !state.writable ? 'disabled title="只读挂载不可删除"' : '';

            return `
                <div class="inspector-row">
                    <div class="inspector-row-left">
                        ${isDir
                            ? `<span class="item-icon folder">${U.ICONS.folder}</span>`
                            : `<input type="checkbox" class="ins-cb" data-path="${U.escapeHtml(r.path)}" ${checked ? 'checked' : ''}>`}
                        <div style="min-width:0;flex:1;">
                            <button class="inspector-row-name" data-ins-kind="${r.kind}" data-ins-path="${U.escapeHtml(r.path)}" title="${U.escapeHtml(r.path)}">${U.escapeHtml(r.name)}</button>
                            <div class="inspector-row-meta">${U.escapeHtml(metaText)}</div>
                        </div>
                    </div>
                    <div class="inspector-row-right">
                        <span class="inspector-row-size">${U.formatBytes(r.size)}</span>
                        ${isDir
                            ? `<button class="btn btn-ghost btn-sm ins-arrow-btn" data-ins-drill="${U.escapeHtml(r.path)}" title="进入目录">›</button>`
                            : `<button class="btn btn-ghost btn-sm" style="color:var(--danger)" data-ins-del="${U.escapeHtml(r.path)}" ${delDisabled}>删</button>`}
                    </div>
                </div>
            `;
        }).join('');

        listEl.querySelectorAll('.inspector-row').forEach(row => {
            row.ondblclick = (e) => {
                if (e.target.closest('input') || e.target.closest('[data-ins-del]')) return;
                const nameBtn = row.querySelector('[data-ins-kind]');
                if (nameBtn && nameBtn.dataset.insKind === 'folder') {
                    loadExplorerDir(nameBtn.dataset.insPath);
                } else if (nameBtn) {
                    openFileDetails(nameBtn.dataset.insPath);
                }
            };
        });
        listEl.querySelectorAll('[data-ins-kind]').forEach(btn => {
            btn.onclick = () => {
                if (btn.dataset.insKind === 'folder') {
                    loadExplorerDir(btn.dataset.insPath);
                } else {
                    openFileDetails(btn.dataset.insPath);
                }
            };
        });
        listEl.querySelectorAll('[data-ins-drill]').forEach(btn => {
            btn.onclick = () => loadExplorerDir(btn.dataset.insDrill);
        });
        listEl.querySelectorAll('[data-ins-del]').forEach(btn => {
            btn.onclick = () => confirmAndDelete([btn.dataset.insDel]);
        });
        syncSelectAll(listEl);
        listEl.querySelectorAll('.ins-cb').forEach(cb => {
            cb.onchange = () => {
                if (cb.checked) state.inspectorSelected.add(cb.dataset.path);
                else state.inspectorSelected.delete(cb.dataset.path);
                syncSelectAll(listEl);
                updateBulkBtn('inspectorBulkDeleteBtn', state.inspectorSelected);
            };
        });
    }

    function renderBreadcrumbs(rootPath, curPath) {
        const container = document.getElementById('explorerBreadcrumbs');
        const upBtn = document.getElementById('explorerUpBtn');
        upBtn.disabled = curPath === rootPath;

        const rootNorm = rootPath.replace(/\/+$/, '') || '/';
        const curNorm = curPath.replace(/\/+$/, '') || '/';
        const rootName = rootNorm.split('/').filter(Boolean).pop() || rootNorm;
        const crumbs = [{ label: rootName, path: rootPath }];

        if (curNorm !== rootNorm) {
            const rel = rootNorm === '/' ? curNorm.slice(1) : curNorm.slice(rootNorm.length + 1);
            const parts = rel.split('/').filter(Boolean);
            let acc = rootNorm === '/' ? '' : rootNorm;
            for (const part of parts) {
                acc = acc + '/' + part;
                crumbs.push({ label: part, path: acc });
            }
        }

        container.innerHTML = crumbs.map((c, idx) => {
            const isLast = idx === crumbs.length - 1;
            const btn = `<button class="crumb-btn ${isLast ? 'current' : ''}" title="${U.escapeHtml(c.path)}" data-crumb-path="${U.escapeHtml(c.path)}">${U.escapeHtml(c.label)}</button>`;
            return isLast ? btn : btn + '<span class="crumb-sep">/</span>';
        }).join('');

        container.querySelectorAll('.crumb-btn').forEach(btn => {
            btn.onclick = () => loadExplorerDir(btn.dataset.crumbPath);
        });
    }

    function navigateUpExplorer() {
        const data = state.explorerChildren;
        if (!data || data.path === data.rootPath) return;
        const idx = data.path.lastIndexOf('/');
        const parent = idx <= 0 ? '/' : data.path.slice(0, idx);
        loadExplorerDir(parent.length >= data.rootPath.length ? parent : data.rootPath);
    }

    function renderExplorerChart() {
        const data = state.explorerChildren;
        if (!data) return;
        const allItems = [
            ...(data.folders || []).map(f => ({ name: f.name, path: f.path, size: f.size, fileCount: f.fileCount, folderCount: f.folderCount, kind: 'folder' })),
            ...(data.files || []).map(f => ({ name: f.name, path: f.path, size: f.size, kind: 'file' }))
        ].sort((a, b) => b.size - a.size);
        const items = allItems.slice(0, state.topLimit);
        const activePath = state.inspectedNode ? state.inspectedNode.path : '';
        const barListEl = document.getElementById('overviewBarList');
        const chartStageEl = document.getElementById('overviewFolderChart');

        renderHeroDonut();

        if (state.chartMode === 'bar' && barListEl) {
            barListEl.classList.remove('hidden');
            if (chartStageEl) chartStageEl.classList.add('hidden');

            if (!items.length) {
                barListEl.innerHTML = '<div style="padding:36px 12px;text-align:center;color:var(--ink-muted);font-size:13px;">当前目录为空</div>';
                return;
            }

            const totalSum = allItems.reduce((s, x) => s + (x.size || 0), 0) || 1;
            const maxSize = Math.max(items[0].size || 0, 1);

            barListEl.innerHTML = items.map((it, idx) => {
                const isDir = it.kind === 'folder';
                const pct = ((it.size || 0) / totalSum) * 100;
                const barW = Math.max(4, ((it.size || 0) / maxSize) * 100);
                const selected = activePath && it.path === activePath ? 'selected' : '';
                const meta = isDir
                    ? `${it.folderCount || 0} 目录 · ${it.fileCount || 0} 文件`
                    : '文件';
                return `
                    <div class="bar-row ${selected}" data-bar-idx="${idx}">
                        <div class="br-top">
                            <div class="br-left">
                                <span class="br-ico ${idx === 0 ? 'top1' : ''}">${isDir ? U.ICONS.folder : U.ICONS.file}</span>
                                <span class="br-name" title="${U.escapeHtml(it.path)}">${isDir ? '/' : ''}${U.escapeHtml(it.name)}</span>
                                <span class="br-meta">${U.escapeHtml(meta)}</span>
                            </div>
                            <div class="br-right">
                                <span class="br-size">${U.formatBytes(it.size || 0)}</span>
                                <span class="br-pct">${pct.toFixed(1)}%</span>
                            </div>
                        </div>
                        <div class="br-track"><div class="br-fill c${idx % 6}" style="width:${barW.toFixed(1)}%"></div></div>
                    </div>`;
            }).join('');

            barListEl.querySelectorAll('.bar-row').forEach(row => {
                const idx = Number(row.dataset.barIdx);
                const item = items[idx];
                if (item?.kind === 'folder') row.dataset.folderPath = item.path;
                row.onclick = () => {
                    if (!item) return;
                    if (item.kind === 'folder' && item.path) {
                        if (window.innerWidth <= 860) {
                            loadExplorerDir(item.path);
                        } else {
                            inspectFolderNode(item, true);
                        }
                    } else if (item.path) {
                        openFileDetails(item.path);
                    }
                };
                row.ondblclick = () => {
                    if (item && item.kind === 'folder' && item.path) {
                        loadExplorerDir(item.path);
                    }
                };
            });
            return;
        }

        if (barListEl) barListEl.classList.add('hidden');
        if (chartStageEl) chartStageEl.classList.remove('hidden');

        Charts.renderFolderChart(
            'overviewFolderChart',
            items,
            state.chartMode,
            activePath,
            item => {
                if (item.kind === 'folder' && item.path) {
                    // 若用户点击的是已处于选中高亮状态的同一个目录，直接下钻进入
                    if (state.inspectedNode && state.inspectedNode.path === item.path) {
                        loadExplorerDir(item.path);
                    } else {
                        inspectFolderNode(item, true);
                    }
                } else if (item.path) {
                    openFileDetails(item.path);
                }
            },
            item => {
                if (item.kind === 'folder' && item.path) {
                    loadExplorerDir(item.path);
                }
            }
        );
        Charts.resizeAll();
    }

    // =========================================================================
    // 大文件 / 冷数据 / 重复文件 / 历史 / 设置
    // =========================================================================
    // 全选只作用于当前可见列表。翻页或筛选时丢弃旧选择，避免删除不可见项。
    function syncSelectAll(list) {
        const master = list.id === 'inspectorList'
            ? document.getElementById('inspectorSelectAll')
            : list.closest('table').querySelector('thead input');
        const count = list.querySelectorAll('input[type="checkbox"]').length;
        const checked = list.querySelectorAll('input:checked').length;
        master.disabled = count === 0;
        master.checked = count > 0 && checked === count;
        master.indeterminate = checked > 0 && checked < count;
    }

    let largeRequest = 0;
    let coldRequest = 0;
    async function loadLargeFiles(page = 1) {
        if (!state.currentScanId) return;
        const seq = ++largeRequest;
        const snapshot = state.snapshotSeq;
        const scanId = state.currentScanId;
        const sortParts = (document.getElementById('fileSortSelect').value || 'size:desc').split(':');
        const data = await API.scanFiles(scanId, {
            q: document.getElementById('fileSearchInput').value.trim(),
            type: document.getElementById('fileTypeSelect').value,
            minSize: document.getElementById('fileMinSizeSelect').value,
            sort: sortParts[0],
            order: sortParts[1],
            page,
            pageSize: 50
        });
        if (seq !== largeRequest || snapshot !== state.snapshotSeq || scanId !== state.currentScanId) return;
        state.largePage = page;
        state.largeSelected.clear();
        state.loadedLargeScanId = scanId;
        state.largeItems = data.items || [];
        state.largeTotal = data.total || 0;
        renderFileTable('largeFilesBody', 'largeFilesSummary', 'largeFilesPager', state.largeItems, state.largeTotal, page, 50, state.largeSelected, 'largeBulkDeleteBtn', loadLargeFiles);
        if (state.view === 'largeFiles') updatePageHeader();
    }

    async function loadColdFiles(page = 1) {
        if (!state.currentScanId) return;
        const seq = ++coldRequest;
        const snapshot = state.snapshotSeq;
        const scanId = state.currentScanId;
        const data = await API.coldFiles(scanId, {
            olderThanDays: document.getElementById('coldDaysSelect').value,
            minSize: document.getElementById('coldMinSizeSelect').value,
            page,
            pageSize: 50
        });
        if (seq !== coldRequest || snapshot !== state.snapshotSeq || scanId !== state.currentScanId) return;
        state.coldPage = page;
        state.coldSelected.clear();
        state.loadedColdScanId = scanId;
        state.coldItems = data.items || [];
        state.coldTotal = data.total || 0;
        renderFileTable('coldFilesBody', 'coldSummary', 'coldFilesPager', state.coldItems, state.coldTotal, page, 50, state.coldSelected, 'coldBulkDeleteBtn', loadColdFiles);
        if (state.view === 'coldFiles') updatePageHeader();
    }

    function renderFileTable(tbodyId, summaryId, pagerId, items, total, page, pageSize, selectedSet, bulkBtnId, onPageChange) {
        const tbody = document.getElementById(tbodyId);
        const summary = document.getElementById(summaryId);
        const pager = document.getElementById(pagerId);

        const wrap = tbody.closest('.table-wrap');
        wrap.scrollTop = 0;
        wrap.scrollLeft = 0;
        summary.textContent = `共匹配 ${total.toLocaleString()} 个文件（当前第 ${page} 页）`;
        updateBulkBtn(bulkBtnId, selectedSet);

        if (!items.length) {
            tbody.innerHTML = '<tr><td colspan="7" style="text-align:center;color:var(--ink-muted);padding:32px;">没有符合条件的文件</td></tr>';
            pager.innerHTML = '';
            syncSelectAll(tbody);
            return;
        }

        tbody.innerHTML = items.map(f => {
            const checked = selectedSet.has(f.path);
            const delDisabled = !state.writable ? 'disabled title="只读目录无法删除"' : '';
            return `
                <tr>
                    <td class="col-check"><input type="checkbox" class="row-cb" data-path="${U.escapeHtml(f.path)}" ${checked ? 'checked' : ''}></td>
                    <td>
                        <div class="name-cell">
                            <span class="item-icon">${U.ICONS.file}</span>
                            <button class="name-btn" data-detail-path="${U.escapeHtml(f.path)}" title="${U.escapeHtml(f.name)}">${U.escapeHtml(f.name)}</button>
                        </div>
                    </td>
                    <td><div class="path-cell" title="${U.escapeHtml(f.path)}">${U.escapeHtml(f.parentPath || f.path)}</div></td>
                    <td class="col-size"><strong>${U.formatBytes(f.size)}</strong></td>
                    <td class="col-type"><span class="badge badge-neutral">${U.escapeHtml(U.typeLabel(f.type))}</span></td>
                    <td class="col-time">${U.formatTimeSec(f.mtime)}</td>
                    <td class="col-act">
                        <div class="table-act-group">
                            <button class="btn btn-ghost btn-sm" data-smb-dir="${U.escapeHtml(f.parentPath || parentDirPath(f.path))}" title="复制所在文件夹 SMB 路径">SMB</button>
                            <button class="btn btn-ghost btn-sm" data-detail-path="${U.escapeHtml(f.path)}">详情</button>
                            <button class="btn btn-ghost btn-sm" style="color:var(--danger)" data-del-path="${U.escapeHtml(f.path)}" ${delDisabled}>删除</button>
                        </div>
                    </td>
                </tr>
            `;
        }).join('');

        tbody.querySelectorAll('[data-smb-dir]').forEach(btn => {
            btn.onclick = () => copySmbPath(btn.dataset.smbDir);
        });
        tbody.querySelectorAll('[data-detail-path]').forEach(btn => {
            btn.onclick = () => openFileDetails(btn.dataset.detailPath);
        });
        tbody.querySelectorAll('[data-del-path]').forEach(btn => {
            btn.onclick = () => confirmAndDelete([btn.dataset.delPath]);
        });
        syncSelectAll(tbody);
        tbody.querySelectorAll('.row-cb').forEach(cb => {
            cb.onchange = () => {
                if (cb.checked) selectedSet.add(cb.dataset.path);
                else selectedSet.delete(cb.dataset.path);
                syncSelectAll(tbody);
                updateBulkBtn(bulkBtnId, selectedSet);
            };
        });

        const totalPages = Math.max(1, Math.ceil(total / pageSize));
        pager.innerHTML = `
            <button class="btn btn-secondary btn-sm" ${page <= 1 ? 'disabled' : ''} id="${pagerId}_prev">上一页</button>
            <span class="table-meta" style="margin:0 6px;">${page} / ${totalPages}</span>
            <button class="btn btn-secondary btn-sm" ${page >= totalPages ? 'disabled' : ''} id="${pagerId}_next">下一页</button>
        `;
        const changePage = async target => {
            try {
                await onPageChange(target);
                if (wrap.getBoundingClientRect().top < 0) summary.scrollIntoView({ block: 'start' });
            } catch (err) {
                U.toast('翻页失败：' + err.message, 'error');
            }
        };
        document.getElementById(`${pagerId}_prev`).onclick = () => changePage(page - 1);
        document.getElementById(`${pagerId}_next`).onclick = () => changePage(page + 1);
    }

    function resetDuplicateReport() {
        state.dupSelected.clear();
        state.dupReport = null;
        state.dupPage = 0;
        dupEl('dupActions').classList.add('hidden');
        dupEl('dupPager').classList.add('hidden');
        if (!linkBusy()) dupEl('linkCard').classList.add('hidden');
        document.getElementById('dupGroupsContainer').innerHTML = '';
        document.getElementById('dupSelectKeepNewestBtn').classList.add('hidden');
        document.getElementById('dupSelectKeepOldestBtn').classList.add('hidden');
        document.getElementById('dupHardlinkAllBtn')?.classList.add('hidden');
        document.getElementById('dupBulkHardlinkBtn')?.classList.add('hidden');
        document.getElementById('dupBulkDeleteBtn').classList.add('hidden');
        if (!state.wasDupScanning) {
            document.getElementById('dupSummary').textContent = '极速采样只筛选疑似副本。删除或合并前会逐字节复核，内容不同的文件会保留。';
            document.getElementById('navDupCount').classList.add('hidden');
        }
    }

    function stopDupPolling() {
        if (state.dupPollTimer) {
            clearInterval(state.dupPollTimer);
            state.dupPollTimer = null;
        }
    }

    function ensureDupPolling() {
        if (state.dupPollTimer) return;
        state.dupPollTimer = setInterval(async () => {
            try {
                const snap = await API.duplicatesStatus();
                handleDuplicateStatus(snap);
            } catch (_) {}
        }, 500);
    }

    async function syncDuplicateStatusOnce() {
        syncLinkProgress();
        const snap = await API.duplicatesStatus();
        handleDuplicateStatus(snap);
    }

    function restoreDupNavBadge() {
        const badge = document.getElementById('navDupCount');
        if (!badge || linkBusy()) return;
        if (state.dupReport && state.dupReport.groupCount > 0) {
            badge.textContent = String(state.dupReport.groupCount);
            badge.classList.remove('hidden');
        } else {
            badge.classList.add('hidden');
        }
    }

    function handleDuplicateStatus(snap) {
        const runBtn = document.getElementById('runDupCheckBtn');
        const cancelTopBtn = document.getElementById('cancelDupCheckBtn');
        const cancelProgBtn = document.getElementById('cancelDupProgBtn');
        const minSizeSel = document.getElementById('dupMinSizeSelect');
        const modeSel = document.getElementById('dupModeSelect');
        const banner = document.getElementById('dupProgressBanner');
        const stageEl = document.getElementById('dupProgStage');
        const pctEl = document.getElementById('dupProgPct');
        const statsEl = document.getElementById('dupProgStats');
        const barEl = document.getElementById('dupProgBar');
        const pathEl = document.getElementById('dupProgPath');
        const summaryEl = document.getElementById('dupSummary');
        const navBadge = document.getElementById('navDupCount');

        if (snap && snap.running) {
            if (!state.wasDupScanning && snap.scanId === state.currentScanId) {
                resetDuplicateReport();
                updatePageHeader();
            }
            state.wasDupScanning = true;
            state.dupLiveSnap = snap;

            const pct = Math.max(0, Math.min(100, Number(snap.progressPct) || 0));
            if (banner) banner.classList.remove('hidden');
            if (cancelTopBtn) cancelTopBtn.classList.remove('hidden');
            if (runBtn) {
                runBtn.disabled = true;
                runBtn.textContent = '查重中...';
            }
            if (minSizeSel) minSizeSel.disabled = true;
            if (modeSel) modeSel.disabled = true;
            if (stageEl) stageEl.textContent = snap.stageLabel || '正在查重...';
            if (pctEl) pctEl.textContent = `${pct.toFixed(1)}%`;
            if (barEl) barEl.style.width = `${pct.toFixed(1)}%`;

            if (statsEl) {
                const elapsed = U.formatDuration(Number(snap.elapsedMs) || 0);
                if (snap.stage === 'partial_hash') {
                    statsEl.textContent = `候选文件 ${Number(snap.partialDone || 0).toLocaleString()} / ${Number(snap.candidateFiles || 0).toLocaleString()} · 耗时 ${elapsed}`;
                } else if (snap.stage === 'full_hash') {
                    const bytesInfo = snap.totalBytes > 0
                        ? ` · 已校验 ${U.formatBytes(snap.processedBytes || 0)} / ${U.formatBytes(snap.totalBytes)}`
                        : '';
                    const speedInfo = snap.speedBytesPerSec > 0 ? ` · ${U.formatBytes(snap.speedBytesPerSec)}/s` : '';
                    const etaInfo = snap.etaMs > 0 ? ` · 预计剩余 ${U.formatDuration(snap.etaMs)}` : '';
                    const foundInfo = snap.groupsFound > 0 ? ` · 已发现 ${snap.groupsFound} 组` : '';
                    statsEl.textContent = `文件 ${Number(snap.fullHashDone || 0).toLocaleString()} / ${Number(snap.fullHashTotal || 0).toLocaleString()}${bytesInfo}${speedInfo}${etaInfo}${foundInfo} · 耗时 ${elapsed}`;
                } else if (snap.stage === 'aggregating') {
                    statsEl.textContent = `正在整理重复分组 · 已发现 ${Number(snap.groupsFound || 0).toLocaleString()} 组 · 耗时 ${elapsed}`;
                } else {
                    statsEl.textContent = `正在筛选同大小候选文件... · 耗时 ${elapsed}`;
                }
            }
            if (summaryEl && snap.mode === 'full' && snap.stage === 'full_hash' && Number(snap.totalBytes) > 50 * 1024 * 1024 * 1024) {
                summaryEl.textContent = '提示：待全量校验数据超过 50 GB，如需快速预览可点「停止查重」后切换「极速多点校验」（删除或硬链接前仍会全量复核）。';
            }
            if (pathEl) pathEl.textContent = snap.currentPath || '';
            if (navBadge) {
                navBadge.textContent = `${Math.round(pct)}%`;
                navBadge.classList.remove('hidden');
            }
            ensureDupPolling();
            return;
        }

        stopDupPolling();
        if (banner) banner.classList.add('hidden');
        if (cancelTopBtn) {
            cancelTopBtn.classList.add('hidden');
            cancelTopBtn.disabled = false;
            cancelTopBtn.textContent = '停止查重';
        }
        if (cancelProgBtn) {
            cancelProgBtn.disabled = false;
            cancelProgBtn.textContent = '停止查重';
        }
        if (runBtn) {
            runBtn.disabled = !!state.dupOperation || !!linkBusy();
            runBtn.textContent = '开始查重';
        }
        if (minSizeSel) minSizeSel.disabled = !!linkBusy() || !!state.dupOperation;
        if (modeSel) modeSel.disabled = !!linkBusy() || !!state.dupOperation;

        if (state.wasDupScanning) {
            state.wasDupScanning = false;
            state.dupLiveSnap = null;
            if (snap && snap.status === 'completed' && snap.report) {
                if (snap.scanId === state.currentScanId) {
                    state.dupReport = snap.report;
                    state.dupSelected.clear();
                    renderDuplicates(snap.report);
                    updatePageHeader();
                    if (snap.report.groupCount > 0) {
                        U.toast(`查重完成：发现 ${snap.report.groupCount} 组${snap.report.mode === 'fast' ? '疑似重复' : '重复'}文件，预计可释放 ${U.formatBytes(snap.report.reclaimableBytes)}`, 'ok');
                    } else {
                        U.toast('查重完成，未发现重复文件', 'info');
                    }
                } else {
                    restoreDupNavBadge();
                    U.toast('后台查重已完成（对应另一快照），切换回该存储卷后可查看', 'info');
                }
            } else if (snap && snap.status === 'cancelled') {
                if (snap.report && snap.report.groupCount > 0 && snap.scanId === state.currentScanId) {
                    state.dupReport = snap.report;
                    state.dupSelected.clear();
                    renderDuplicates(snap.report);
                    updatePageHeader();
                    U.toast(`已停止查重，保留 ${snap.report.groupCount} 组结果`, 'info');
                } else {
                    restoreDupNavBadge();
                    if (summaryEl) {
                        summaryEl.textContent = snap.message || '已停止重复文件扫描（已完成文件的哈希缓存已保留，下次查重将自动跳过）。';
                    }
                    U.toast('已停止重复文件扫描', 'info');
                }
            } else if (snap && snap.status === 'failed') {
                restoreDupNavBadge();
                U.toast('查重失败: ' + (snap.message || '未知错误'), 'error');
            } else {
                restoreDupNavBadge();
            }
        } else if (!state.dupReport && !state.dupOperation && snap?.report && snap.report.scanId === state.currentScanId) {
            // 刷新或切回快照时，只恢复对应报告，不恢复勾选项或重复弹出提示。
            state.dupReport = snap.report;
            state.dupSelected.clear();
            if (modeSel) modeSel.value = snap.report.mode;
            if (minSizeSel && Array.from(minSizeSel.options).some(o => Number(o.value) === snap.report.minSize)) {
                minSizeSel.value = String(snap.report.minSize);
            }
            renderDuplicates(snap.report);
            updatePageHeader();
        } else {
            restoreDupNavBadge();
        }
    }

    async function runDuplicateCheck() {
        if (!state.currentScanId || state.dupOperation || linkBusy() || state.wasDupScanning) return;
        const minSize = Number(document.getElementById('dupMinSizeSelect').value || 1048576);
        const mode = document.getElementById('dupModeSelect')?.value || 'full';
        try {
            dupEl('runDupCheckBtn').disabled = true;
            const snap = await API.startDuplicates(state.currentScanId, minSize, mode);
            handleDuplicateStatus(snap);
            ensureDupPolling();
        } catch (err) {
            if (err.status === 409) {
                syncDuplicateStatusOnce().catch(() => {});
            }
            lockDupControls();
            U.toast('查重失败: ' + err.message, 'error');
        }
    }

    async function cancelDuplicateCheck() {
        const cancelTopBtn = document.getElementById('cancelDupCheckBtn');
        const cancelProgBtn = document.getElementById('cancelDupProgBtn');
        [cancelTopBtn, cancelProgBtn].forEach(b => {
            if (b) {
                b.disabled = true;
                b.textContent = '正在停止...';
            }
        });
        try {
            await API.cancelDuplicates();
            syncDuplicateStatusOnce().catch(() => {});
            ensureDupPolling();
        } catch (err) {
            [cancelTopBtn, cancelProgBtn].forEach(b => {
                if (b) {
                    b.disabled = false;
                    b.textContent = '停止查重';
                }
            });
            U.toast('停止查重失败: ' + err.message, 'error');
        }
    }

    function inodeDev(inodeKey) {
        if (!inodeKey) return '';
        const idx = String(inodeKey).indexOf(':');
        return idx > 0 ? String(inodeKey).slice(0, idx) : '';
    }

    function countDistinctPhysicalInodes(files) {
        const seen = new Set();
        let count = 0;
        (files || []).forEach(f => {
            if (!f.inodeKey) {
                count++;
                return;
            }
            if (!seen.has(f.inodeKey)) {
                seen.add(f.inodeKey);
                count++;
            }
        });
        return count;
    }

    function updateDupActionBtns() {
        const n = state.dupSelected.size;
        dupEl('dupSelectedCount').textContent = n ? '已选 ' + n + ' 项' : '批量勾选';
        dupEl('dupClear').classList.toggle('hidden', n === 0);
        const hlBtn = document.getElementById('dupBulkHardlinkBtn');
        const delBtn = document.getElementById('dupBulkDeleteBtn');
        const hlAllBtn = document.getElementById('dupHardlinkAllBtn');
        if (hlBtn) {
            hlBtn.classList.toggle('hidden', n === 0 || !state.writable);
            hlBtn.textContent = `硬链接选中 (${n})`;
        }
        if (delBtn) {
            delBtn.classList.toggle('hidden', n === 0 || !state.writable);
            delBtn.textContent = `复核并删除 (${n})`;
        }
        if (hlAllBtn) {
            const hasGroups = !!(state.dupReport && state.dupReport.groupCount > 0);
            hlAllBtn.classList.toggle('hidden', !hasGroups || !state.writable || n > 0);
            hlAllBtn.textContent = '全部硬链接';
        }
    }

    function buildHardlinkPlanForGroup(group, selectedSet) {
        const files = (group && group.files) || [];
        const buckets = new Map();
        files.forEach(f => {
            const dev = inodeDev(f.inodeKey);
            if (!buckets.has(dev)) buckets.set(dev, []);
            buckets.get(dev).push(f);
        });

        const jobs = [];
        let estimatedSavedBytes = 0;
        let skippedCrossDev = 0;

        buckets.forEach(list => {
            const active = selectedSet ? list.filter(f => selectedSet.has(f.path)) : list;
            if (!active.length) return;

            let source = null;
            if (selectedSet) {
                source = list.find(f => !selectedSet.has(f.path)) || active[0];
            } else {
                source = list[0];
            }

            const targets = [];
            const seenOldInodes = new Set();
            const inodeCountsInGroup = new Map();
            files.forEach(f => {
                if (f.inodeKey) {
                    inodeCountsInGroup.set(f.inodeKey, (inodeCountsInGroup.get(f.inodeKey) || 0) + 1);
                }
            });

            active.forEach(f => {
                if (f.path === source.path) return;
                if (source.inodeKey && f.inodeKey && source.inodeKey === f.inodeKey) return;
                targets.push(f.path);
                if (!f.inodeKey) {
                    estimatedSavedBytes += Number(f.size) || 0;
                } else if (!seenOldInodes.has(f.inodeKey)) {
                    const totalWithOld = inodeCountsInGroup.get(f.inodeKey) || 1;
                    const targetsWithOld = active.filter(x => x.path !== source.path && x.inodeKey === f.inodeKey).length;
                    if (targetsWithOld >= totalWithOld) {
                        estimatedSavedBytes += Number(f.size) || 0;
                        seenOldInodes.add(f.inodeKey);
                    }
                }
            });

            if (targets.length > 0) {
                jobs.push({
                    hash: group.hash || '',
                    source: source.path,
                    targets
                });
            } else if (selectedSet && list.length < 2 && buckets.size > 1) {
                skippedCrossDev += active.length;
            }
        });

        return { jobs, estimatedSavedBytes, skippedCrossDev };
    }

    const dupEl = id => document.getElementById(id);
    const linkBusy = () => state.linkStarting || state.linkJob?.running;
    const reportThreshold = n => n === 2147483649 ? '> 2 GB' : '≥ ' + U.formatBytes(n).replace('.00 ', ' ');
    let linkTimer;
    let linkSeq = 0;

    function lockDupControls() {
        const busy = !!(linkBusy() || state.dupOperation);
        dupEl('scanNowBtn').disabled = !!linkBusy() || state.wasScanning;
        for (const id of ['runDupCheckBtn', 'dupModeSelect', 'dupMinSizeSelect']) {
            dupEl(id).disabled = busy || state.wasDupScanning;
        }
        dupEl('dupActions').classList.toggle('hidden', busy || !state.dupReport?.groupCount || !state.writable);
        dupEl('dupGroupsContainer').classList.toggle('dup-busy', busy);
        dupEl('dupGroupsContainer').querySelectorAll('.dup-cb, [data-del-path], [data-hl-group]').forEach(el => {
            if (busy && !el.disabled) {
                el.dataset.locked = '1';
                el.disabled = true;
            } else if (!busy && el.dataset.locked) {
                delete el.dataset.locked;
                el.disabled = false;
            }
        });
    }

    function showLinkProgress(p) {
        const done = p.linked + p.skipped + p.failed;
        const ratio = p.totalBytes ? p.processedBytes / p.totalBytes : done / p.total;
        const pct = p.running ? Math.min(99.9, ratio * 100) : p.cancelled ? Math.min(100, ratio * 100) : 100;
        const speed = p.elapsedMs > 0 ? p.verifiedBytes * 1000 / p.elapsedMs : 0;
        const remaining = Math.max(0, p.totalBytes - p.processedBytes);
        const card = dupEl('linkCard');
        card.classList.remove('hidden');
        card.classList.toggle('link-live', p.running);
        dupEl('openLinkHistory').classList.toggle('hidden', p.running || p.scanId !== state.currentScanId);
        const label = p.running ? (p.stopping ? '正在停止' : p.current ? '硬链接 · 逐字节复核' : '正在准备硬链接')
            : p.result?.historyError ? '操作记录异常' : p.cancelled ? '硬链接已停止' : p.failed ? '硬链接结束，部分文件未合并' : '硬链接完成';
        dupEl('linkStage').textContent = label + (p.scanId === state.currentScanId ? '' : '（其他快照）');
        dupEl('linkPct').textContent = pct.toFixed(1) + '%';
        dupEl('linkBar').style.width = pct + '%';
        dupEl('linkTrack').setAttribute('aria-valuenow', pct.toFixed(1));
        dupEl('linkCount').textContent = done + ' / ' + p.total;
        dupEl('linkBytes').textContent = U.formatBytes(p.verifiedBytes) + (p.totalBytes ? ' / ' + U.formatBytes(p.totalBytes) : '');
        dupEl('linkSpeed').textContent = speed ? U.formatBytes(speed) + '/s' : '—';
        dupEl('linkTime').textContent = !p.running ? '用时 ' + U.formatDuration(p.elapsedMs)
            : speed && p.elapsedMs >= 1000 && remaining ? '预计剩余 ' + U.formatDuration(Math.ceil(remaining / speed) * 1000) : '正在估算用时';
        dupEl('linkSaved').textContent = U.formatBytes(p.savedBytes);
        const counts = '已合并 ' + p.linked + ' · 跳过 ' + p.skipped + ' · 失败 ' + p.failed;
        const detail = p.running ? p.current : p.result?.historyError || p.result?.failed[0]?.error || p.result?.skipped[0]?.reason;
        const line = dupEl('linkCurrent');
        line.textContent = counts;
        if (detail) {
            const name = document.createElement('span');
            name.textContent = p.running ? detail.split('/').slice(-2).join('/') : detail;
            name.title = detail;
            line.appendChild(name);
        }
        const stop = dupEl('linkStop');
        stop.disabled = p.stopping;
        stop.textContent = !p.running ? '关闭' : p.stopping ? '停止中…' : '停止合并';
        stop.onclick = async () => {
            if (!p.running) {
                state.linkJob = null;
                card.classList.add('hidden');
                return;
            }
            stop.disabled = true;
            try {
                await API.cancelHardlinks(p.id);
            } catch (err) {
                if (err.status !== 409) U.toast('停止失败：' + err.message, 'error');
            }
            syncLinkProgress();
        };
        const badge = dupEl('navDupCount');
        if (p.running) {
            badge.textContent = Math.floor(pct) + '%';
            badge.classList.remove('hidden');
        } else restoreDupNavBadge();
    }

    // Poll a single job. Late responses cannot overwrite a newer task.
    async function syncLinkProgress() {
        if (state.linkStarting) return;
        const seq = ++linkSeq;
        clearTimeout(linkTimer);
        const id = state.linkJob?.running ? state.linkJob.id : sessionStorage.getItem('spacemap_link_id') || '';
        let p;
        try {
            p = await API.hardlinkStatus(id);
        } catch (err) {
            if (seq !== linkSeq || !id) return;
            dupEl('linkStage').textContent = '进度暂时不可用，正在重连…';
            linkTimer = setTimeout(syncLinkProgress, 2500);
            return;
        }
        if (seq !== linkSeq) return;
        if (!p?.running && (!id || id !== p.id || !p.result)) {
            if (id) {
                sessionStorage.removeItem('spacemap_link_id');
                state.linkJob = null;
                dupEl('linkCard').classList.add('hidden');
                lockDupControls();
                U.toast('未找到上次硬链接任务，请重新查重确认结果', 'info');
            }
            return;
        }
        const changed = state.linkJob?.id !== p.id || !p.running;
        state.linkJob = p;
        showLinkProgress(p);
        if (changed) lockDupControls();
        if (p.running) {
            sessionStorage.setItem('spacemap_link_id', p.id);
            linkTimer = setTimeout(syncLinkProgress, 600);
            return;
        }
        sessionStorage.removeItem('spacemap_link_id');
        await applyLinkResult(p.scanId, p.result);
        if (state.view === 'history' && state.showLinks) loadLinkHistory();
        if (state.view !== 'duplicates') U.toast(dupEl('linkStage').textContent + '，已合并 ' + p.linked + ' 个副本', 'info');
        if (p.cancelled) U.toast('已停止，已完成的硬链接仍然保留', 'info');
    }

    function startDupOperation(text) {
        const controller = new AbortController();
        state.dupOperation = controller;
        lockDupControls();
        document.getElementById('dupOperationText').textContent = text;
        document.getElementById('dupOperation').classList.remove('hidden');
        document.getElementById('stopDupOperation').onclick = () => controller.abort();
        document.getElementById('runDupCheckBtn').disabled = true;
        return controller.signal;
    }

    function endDupOperation() {
        state.dupOperation = null;
        lockDupControls();
        document.getElementById('dupOperation').classList.add('hidden');
        document.getElementById('stopDupOperation').onclick = null;
        document.getElementById('runDupCheckBtn').disabled = state.wasDupScanning;
    }

    async function handleDupInterruption(scanId) {
        U.toast('已请求停止。已执行的操作不会撤销，请重新查重确认结果。', 'info');
        if (state.currentScanId === scanId) {
            await loadScanSnapshot(scanId).catch(() => U.toast('快照刷新失败，请手动刷新', 'error'));
        }
    }

    async function confirmAndHardlinkGroups(groups, selectedSet) {
        if (linkBusy() || state.dupOperation || state.wasDupScanning) {
            U.toast('请等待当前查重或清理操作完成', 'info');
            return;
        }
        const scanId = state.currentScanId;
        if (!groups || !groups.length) return;
        if (!state.writable) {
            U.toast('当前扫描路径为只读挂载或无写入权限，无法创建硬链接', 'error');
            return;
        }

        const jobs = [];
        const previewItems = [];
        let targetCount = 0;
        let estimatedSaved = 0;
        let skippedCrossDev = 0;

        groups.forEach(g => {
            const plan = buildHardlinkPlanForGroup(g, selectedSet);
            plan.jobs.forEach(j => {
                jobs.push(j);
                j.targets.forEach(t => {
                    targetCount++;
                    previewItems.push(`${t}  →  链接至 ${j.source}`);
                });
            });
            estimatedSaved += plan.estimatedSavedBytes;
            skippedCrossDev += plan.skippedCrossDev;
        });

        if (!jobs.length || targetCount === 0) {
            U.toast('所选重复文件分布在不同存储卷或已共享硬链接，无法跨卷创建硬链接', 'info');
            return;
        }

        const crossHint = skippedCrossDev > 0 ? `（另有 ${skippedCrossDev} 个跨卷文件已自动跳过）` : '';
        const ok = await U.confirmDialog({
            title: `硬链接合并 ${targetCount} 个重复副本`,
            desc: `将使用同目录临时硬链接并原子替换，预计可节省约 ${U.formatBytes(estimatedSaved)} 物理空间${crossHint}。每个副本都会与保留文件逐字节比对，内容不同将跳过。注意：硬链接共享同一份磁盘数据，后续修改任一路径的文件内容会同步影响其他链接副本，但删除其中某个路径不会影响其余副本。`,
            items: previewItems,
            okText: `确认硬链接 (${targetCount})`,
            okClass: 'btn-neon'
        });
        if (!ok || scanId !== state.currentScanId || state.dupOperation || linkBusy()) return;

        state.linkStarting = true;
        ++linkSeq;
        lockDupControls();
        try {
            const job = await API.startHardlinks(scanId, jobs);
            state.linkJob = job;
            sessionStorage.setItem('spacemap_link_id', job.id);
            showLinkProgress(job);
            dupEl('linkCard').scrollIntoView({ block: 'nearest' });
        } catch (err) {
            U.toast('硬链接请求失败：' + err.message, 'error');
        } finally {
            state.linkStarting = false;
            lockDupControls();
            syncLinkProgress();
        }
    }

    async function applyLinkResult(scanId, res) {
        const linked = res.linked || [];

        if (scanId === state.currentScanId && linked.length > 0 && state.dupReport && Array.isArray(state.dupReport.groups)) {
            const inodeByPath = new Map();
            linked.forEach(it => {
                inodeByPath.set(it.target, it.inodeKey);
                state.dupSelected.delete(it.target);
            });

            const nextGroups = [];
            let totalReclaim = 0;
            let totalFiles = 0;
            state.dupReport.groups.forEach(g => {
                const updatedFiles = (g.files || []).map(f =>
                    inodeByPath.has(f.path) ? { ...f, inodeKey: inodeByPath.get(f.path) } : f
                );
                const distinct = countDistinctPhysicalInodes(updatedFiles);
                if (distinct >= 2) {
                    const reclaim = (distinct - 1) * (Number(g.size) || 0);
                    totalReclaim += reclaim;
                    totalFiles += updatedFiles.length;
                    nextGroups.push({
                        ...g,
                        files: updatedFiles,
                        count: updatedFiles.length,
                        reclaimableBytes: reclaim
                    });
                }
            });

            state.dupReport = {
                ...state.dupReport,
                groups: nextGroups,
                groupCount: nextGroups.length,
                duplicateFiles: totalFiles,
                reclaimableBytes: totalReclaim
            };
            renderDuplicates(state.dupReport);
            updatePageHeader();

        }
        if (scanId === state.currentScanId && linked.length > 0) {
            try {
                const ov = await API.scanOverview(scanId);
                if (state.currentScanId !== scanId) return;
                state.overviewData = ov;
                renderOverviewKPIAndSegments();
            } catch (_) {}
        }
    }

    function renderDuplicates(report) {
        const summary = document.getElementById('dupSummary');
        const box = document.getElementById('dupGroupsContainer');
        const keepNewBtn = document.getElementById('dupSelectKeepNewestBtn');
        const keepOldBtn = document.getElementById('dupSelectKeepOldestBtn');
        const countBadge = document.getElementById('navDupCount');

        const pageSize = 20;
        const pageCount = Math.ceil((report?.groups?.length || 0) / pageSize);
        state.dupPage = Math.min(state.dupPage, Math.max(0, pageCount - 1));
        const offset = state.dupPage * pageSize;
        dupEl('dupPager').classList.toggle('hidden', pageCount <= 1);
        dupEl('dupPageInfo').textContent = (state.dupPage + 1) + ' / ' + pageCount;
        dupEl('dupPrev').disabled = !state.dupPage;
        dupEl('dupNext').disabled = state.dupPage + 1 >= pageCount;
        const changePage = delta => {
            state.dupPage += delta;
            renderDuplicates(report);
            (linkBusy() ? dupEl('linkCard') : dupEl('dupSummary')).scrollIntoView({ block: 'start' });
        };
        dupEl('dupPrev').onclick = () => changePage(-1);
        dupEl('dupNext').onclick = () => changePage(1);
        dupEl('dupClear').onclick = () => {
            state.dupSelected.clear();
            renderDuplicates(report);
        };
        const skippedNote = report?.skippedFiles ? ` · 跳过 ${report.skippedFiles} 个已变化或无法读取的文件` : '';
        if (!report || !report.groups || !report.groups.length) {
            summary.textContent = `未发现满足阈值（${reportThreshold(report?.minSize || 0)}）的内容重复文件。${skippedNote}`;
            box.innerHTML = '<div style="padding:36px;text-align:center;color:var(--ink-muted);font-size:13px;">未发现重复文件</div>';
            keepNewBtn.classList.add('hidden');
            keepOldBtn.classList.add('hidden');
            countBadge.classList.add('hidden');
            updateDupActionBtns();
            lockDupControls();
            return;
        }

        const isFastMode = report.mode === 'fast';
        const modeNote = isFastMode ? '极速采样 · 疑似重复' : '全量校验';
        const partialNote = report.partial ? ' · 部分结果（已手动停止）' : '';
        countBadge.textContent = String(report.groupCount);
        countBadge.classList.remove('hidden');
        summary.innerHTML = `<span class="badge ${isFastMode ? 'badge-warn' : 'badge-ok'}">${modeNote}</span>
            <span>${reportThreshold(report.minSize)} · ${report.groupCount} 组 · ${report.duplicateFiles.toLocaleString()} 个文件${partialNote}${skippedNote}</span>
            <span>预计可释放 <strong>${U.formatBytes(report.reclaimableBytes)}</strong></span>
            <span class="dup-note">合并和删除前逐字节复核${pageCount > 1 ? ' · 批量勾选覆盖所有页' : ''}</span>`;
        keepNewBtn.classList.remove('hidden');
        keepOldBtn.classList.remove('hidden');
        updateDupActionBtns();

        const formatDupHashLabel = (h) => {
            const s = String(h || '');
            if (s.startsWith('b2t:')) return `BLAKE2b: ${s.slice(4, 20)}...`;
            if (s.startsWith('fast:')) return `采样指纹: ${s.slice(5, 21)}...`;
            return `SHA256: ${s.slice(0, 16)}...`;
        };
        const groupHlBtnText = '硬链接本组';

        box.innerHTML = report.groups.slice(offset, offset + pageSize).map((g, i) => {
            const gIdx = offset + i;
            const inodeCounts = new Map();
            (g.files || []).forEach(f => {
                if (f.inodeKey) {
                    inodeCounts.set(f.inodeKey, (inodeCounts.get(f.inodeKey) || 0) + 1);
                }
            });
            const plan = buildHardlinkPlanForGroup(g, null);
            const hlDisabled = !state.writable || plan.jobs.length === 0;
            const hlTitle = !state.writable
                ? '只读目录无法创建硬链接'
                : (plan.jobs.length === 0 ? '组内文件不在同一存储卷，无法跨卷创建硬链接' : '将本组同卷副本硬链接到保留文件以释放空间');

            const rowsHtml = g.files.map(f => {
                const checked = state.dupSelected.has(f.path);
                const delDisabled = !state.writable ? 'disabled' : '';
                const isAlreadyLinked = f.inodeKey && (inodeCounts.get(f.inodeKey) || 0) > 1;
                const linkedBadge = isAlreadyLinked ? ' <span class="badge badge-ok" style="margin-left:4px;">已硬链接</span>' : '';
                return `
                    <div class="dup-file-row">
                        <div class="dup-file-main">
                            <input type="checkbox" class="dup-cb" data-path="${U.escapeHtml(f.path)}" ${checked ? 'checked' : ''}>
                            <div style="min-width:0;flex:1;">
                                <button class="dup-file-name" data-detail-path="${U.escapeHtml(f.path)}" title="${U.escapeHtml(f.name)}">${U.escapeHtml(f.name)}</button>
                                <div class="dup-file-meta">${linkedBadge} 修改于 ${U.formatTimeSec(f.mtime)}</div>
                                <div class="dup-file-path" title="${U.escapeHtml(f.path)}"><bdi>${U.escapeHtml(f.parentPath || parentDirPath(f.path))}</bdi></div>
                            </div>
                        </div>
                        <div class="path-item-actions">
                            <button class="btn btn-ghost btn-sm" data-smb-dir="${U.escapeHtml(f.parentPath || parentDirPath(f.path))}" title="复制所在文件夹 SMB 路径">SMB</button>
                            <button class="btn btn-ghost btn-sm" data-detail-path="${U.escapeHtml(f.path)}">详情</button>
                            <button class="btn btn-ghost btn-sm" style="color:var(--danger)" data-del-path="${U.escapeHtml(f.path)}" ${delDisabled}>删除</button>
                        </div>
                    </div>
                `;
            }).join('');

            return `
                <div class="dup-group">
                    <div class="dup-group-head">
                        <div>
                            <span class="group-num">#${gIdx+1}</span> <strong>${U.formatBytes(g.size)}</strong> × ${g.count} ·
                            <span class="dup-saving">可释放 ${U.formatBytes(g.reclaimableBytes)}</span>
                        </div>
                        <div class="dup-group-head-right">
                            <span class="dup-hash">${U.escapeHtml(formatDupHashLabel(g.hash))}</span>
                            <button class="btn btn-secondary btn-sm" data-hl-group="${gIdx}" ${hlDisabled ? 'disabled' : ''} title="${U.escapeHtml(hlTitle)}">${groupHlBtnText}</button>
                        </div>
                    </div>
                    <div class="dup-files">${rowsHtml}</div>
                </div>
            `;
        }).join('');

        lockDupControls();
        box.querySelectorAll('.dup-cb').forEach(cb => {
            cb.onchange = () => {
                if (cb.checked) state.dupSelected.add(cb.dataset.path);
                else state.dupSelected.delete(cb.dataset.path);
                updateDupActionBtns();
            };
        });
        box.querySelectorAll('[data-hl-group]').forEach(btn => {
            btn.onclick = () => {
                const idx = Number(btn.dataset.hlGroup);
                const grp = state.dupReport && state.dupReport.groups && state.dupReport.groups[idx];
                if (grp) confirmAndHardlinkGroups([grp], null);
            };
        });
        box.querySelectorAll('[data-smb-dir]').forEach(btn => {
            btn.onclick = () => copySmbPath(btn.dataset.smbDir);
        });
        box.querySelectorAll('[data-detail-path]').forEach(btn => {
            btn.onclick = () => openFileDetails(btn.dataset.detailPath);
        });
        box.querySelectorAll('[data-del-path]').forEach(btn => {
            btn.onclick = () => confirmAndDelete([btn.dataset.delPath], true);
        });
    }

    function autoSelectDuplicateStrategy(keepMode) {
        if (!state.dupReport || !state.dupReport.groups) return;
        state.dupSelected.clear();
        state.dupReport.groups.forEach(g => {
            if (!g.files || g.files.length < 2) return;
            const sorted = g.files.slice().sort((a, b) => a.mtime - b.mtime);
            const keepIndex = keepMode === 'newest' ? sorted.length - 1 : 0;
            sorted.forEach((f, idx) => {
                if (idx !== keepIndex) state.dupSelected.add(f.path);
            });
        });
        renderDuplicates(state.dupReport);
    }

    const historyBadges = {
        linked: ['已合并', 'badge-ok'],
        skipped: ['已跳过', 'badge-neutral'],
        failed: ['失败', 'badge-danger'],
        cancelled: ['已取消', 'badge-neutral'],
        pending: ['待确认', 'badge-warn'],
        interrupted: ['结果未知', 'badge-warn']
    };
    let historySeq = 0;
    let historyTimer;
    let historyPage = 1;

    function setHistoryMode(links) {
        state.showLinks = links;
        dupEl('linkHistory').classList.toggle('hidden', !links);
        document.querySelectorAll('#view-history .scan-history').forEach(el => el.classList.toggle('hidden', links));
        for (const [id, pressed] of [['showLinkHistory', links], ['showScanHistory', !links]]) {
            dupEl(id).classList.toggle('active', pressed);
            dupEl(id).setAttribute('aria-pressed', String(pressed));
        }
        updatePageHeader();
        if (links && state.view === 'history') loadLinkHistory();
        else if (!links) {
            Charts.renderTrendChart('historyTrendChart', state.scansList);
            Charts.resizeAll();
        }
    }

    async function loadLinkHistory(page = 1) {
        clearTimeout(historyTimer);
        const seq = ++historySeq;
        const root = state.selectedRootPath;
        const list = dupEl('linkHistoryList');
        const summary = dupEl('linkHistorySummary');
        const pager = dupEl('linkHistoryPager');
        list.replaceChildren();
        pager.classList.add('hidden');
        summary.textContent = root ? '正在读取记录…' : '请先授权并选择共享目录。';
        if (!root) return;
        const status = dupEl('linkFilter').value;
        const q = dupEl('linkQuery').value.trim();
        try {
            const res = await API.hardlinkHistory({rootPath: root, page, status, q});
            if (seq !== historySeq || root !== state.selectedRootPath) return;
            historyPage = res.page;
            if (!res.total) {
                summary.textContent = status || q ? '没有匹配的记录，请调整搜索条件。' : '此目录暂无硬链接记录。仅记录从 v2.6.1 起在 SpaceMap 中执行的合并。';
                return;
            }
            summary.textContent = '当前目录 · ' + res.total + ' 条记录 · 按任务从新到旧排列';
            list.innerHTML = res.items.map(item => {
                const [label, badge] = historyBadges[item.status] || historyBadges.interrupted;
                const detail = item.status === 'linked' ? '节省 ' + U.formatBytes(item.savedBytes) : item.reason;
                return `<article class="link-entry">
                    <div class="link-facts">
                        <span class="badge ${badge}">${label}</span>
                        <time>${U.formatTimeMs(item.timeMs)}</time>
                        ${detail ? `<span class="link-reason">${U.escapeHtml(detail)}</span>` : ''}
                    </div>
                    <div class="link-paths">
                        <span>源文件</span><bdi>${U.escapeHtml(item.source)}</bdi>
                        <span>目标</span><bdi>${U.escapeHtml(item.target)}</bdi>
                    </div>
                </article>`;
            }).join('');
            pager.classList.toggle('hidden', res.pages <= 1);
            dupEl('linkPage').textContent = res.page + ' / ' + res.pages;
            dupEl('linkPrev').disabled = res.page <= 1;
            dupEl('linkNext').disabled = res.page >= res.pages;
        } catch (err) {
            if (seq === historySeq) summary.textContent = err.message;
        }
    }

    function renderHistoryTable() {
        const tbody = document.getElementById('historyTableBody');
        if (!tbody) return;
        if (!state.scansList.length) {
            tbody.innerHTML = '<tr><td colspan="7" style="text-align:center;color:var(--ink-muted);padding:24px;">暂无历史记录</td></tr>';
            return;
        }
        const statusMap = {
            completed: ['已完成', 'badge-ok'],
            partial: ['部分快照', 'badge-warn'],
            running: ['扫描中', 'badge-warn'],
            cancelled: ['已取消', 'badge-neutral'],
            failed: ['失败', 'badge-danger']
        };
        tbody.innerHTML = state.scansList.map(s => {
            const [stLabel, stCls] = statusMap[s.status] || [s.status, 'badge-neutral'];
            const activeMark = s.id === state.currentScanId ? ' <span class="badge badge-ok">当前</span>' : '';
            return `
                <tr>
                    <td>${U.formatTimeMs(s.startedAt)}${activeMark}</td>
                    <td><div class="path-cell" title="${U.escapeHtml(s.rootPath)}">${U.escapeHtml(s.rootPath)}</div></td>
                    <td><span class="badge ${stCls}">${stLabel}</span></td>
                    <td data-label="实际占用" class="col-size"><strong>${U.formatBytes(s.uniqueSize)}</strong></td>
                    <td data-label="硬链接省" class="col-num">${U.formatBytes(s.hardlinkSaved)}</td>
                    <td data-label="文件 / 目录" class="col-num">${(s.totalFiles || 0).toLocaleString()} / ${(s.totalFolders || 0).toLocaleString()}</td>
                    <td class="col-act">
                        <div class="table-act-group">
                            ${s.hasDetails
                                ? `<button class="btn btn-ghost btn-sm" data-load-scan="${s.id}">加载快照</button>`
                                : `<span style="color:var(--ink-muted);margin-right:6px;">仅摘要</span>`}
                            <button class="btn btn-ghost btn-sm" style="color:var(--danger)" data-del-scan="${s.id}">删除</button>
                        </div>
                    </td>
                </tr>
            `;
        }).join('');

        tbody.querySelectorAll('[data-load-scan]').forEach(btn => {
            btn.onclick = async () => {
                const oldText = btn.textContent;
                btn.disabled = true;
                btn.textContent = '加载中...';
                try {
                    await loadScanSnapshot(Number(btn.dataset.loadScan));
                    switchView('overview');
                    U.toast('已切换到选定历史快照', 'ok');
                } catch (err) {
                    U.toast(err.message || '加载快照失败', 'error');
                } finally {
                    btn.disabled = false;
                    btn.textContent = oldText;
                }
            };
        });
        tbody.querySelectorAll('[data-del-scan]').forEach(btn => {
            btn.onclick = async () => {
                const ok = await U.confirmDialog({
                    title: '删除扫描历史',
                    desc: '确定删除该条扫描记录及其明细数据吗？不会影响硬盘上的实际文件。',
                    okText: '删除记录'
                });
                if (!ok) return;
                await API.deleteScan(Number(btn.dataset.delScan));
                U.toast('历史记录已删除', 'ok');
                await refreshScansAndView();
            };
        });
    }

    function renderSettingsRoots() {
        const data = state.rootsData;
        if (!data) return;

        const tipEl = document.getElementById('platformPathTip');
        if (data.platform === 'fnos') {
            tipEl.textContent = '飞牛 fnOS：请在「应用中心 → SpaceMap 存储分析 → 应用设置 → 访问权限」中添加允许访问的文件夹（保存后生效）。';
        } else if (data.platform === 'dsm') {
            tipEl.textContent = '请先设置访问密码。在「控制面板 → 共享文件夹 → 编辑 → 权限 → 系统内部用户」给 SpaceMap 授予只读权限，再点「刷新目录」。删除或硬链接才需要读写权限。';
            document.getElementById('newFolderPathInput').placeholder = '共享名、/共享名/子目录 或 /volume1/共享名';
            document.getElementById('dsmRefresh').classList.remove('hidden');
            document.getElementById('discoveredTitle').textContent = '可扫描的共享文件夹 · ' + (data.discovered || []).length;
            const blocked = data.unavailable || [];
            document.getElementById('dsmRestricted').classList.toggle('hidden', blocked.length === 0);
            document.getElementById('dsmRestrictedTitle').textContent = '暂不可扫描 · ' + blocked.length;
            document.getElementById('dsmRestrictedList').innerHTML = blocked.map(r => `
                <div class="path-item">
                    <div class="path-item-info">
                        <div class="path-item-name">${U.escapeHtml(r.name)}</div>
                        <div class="path-item-raw">${U.escapeHtml(r.path)}</div>
                    </div>
                    <span class="badge badge-warn">${r.source === 'dsm:denied' ? '需读取权限' : '无法访问'}</span>
                </div>`).join('');
        } else if (data.platform === 'qnap') {
            tipEl.textContent = '威联通 QNAP：已自动识别 /share 下的共享文件夹，无需繁琐路径映射。';
        } else if (data.platform === 'ugos') {
            tipEl.textContent = '绿联 UGOS Pro：请在「应用中心 → SpaceMap 存储分析 → 应用设置」中添加「扫描文件夹」或勾选允许访问的文件夹（保存后按提示重启应用生效）。';
        } else {
            tipEl.textContent = `当前环境 (${data.platformLabel})：支持自动发现与手动追加合法目录路径。`;
        }

        const sourceLabel = (src) => {
            if (src === 'fnos:accessible') return '系统授权';
            if (src === 'dsm:shared') return '群晖共享目录';
            if (src === 'ugos:shared') return '绿联授权目录';
            if (src === 'env:SCAN_PATHS' && data.platform === 'ugos') return '绿联应用配置';
            if (src && src.startsWith('env:')) return '环境变量';
            if (src && src.startsWith('auto:')) return '自动发现';
            return src || '-';
        };

        const discEl = document.getElementById('discoveredRootsList');
        const discovered = data.discovered || [];
        discEl.innerHTML = discovered.length ? discovered.map(r => `
            <div class="path-item">
                <div class="path-item-info">
                    <div class="path-item-name">${U.escapeHtml(r.name)}</div>
                    <div class="path-item-raw">${U.escapeHtml(r.path)}</div>
                </div>
                <div class="path-item-actions">
                    <span class="badge ${r.writable ? 'badge-ok' : 'badge-warn'}">${r.writable ? '可读写' : '只读'}</span>
                    <span class="badge badge-neutral">${U.escapeHtml(sourceLabel(r.source))}</span>
                </div>
            </div>
        `).join('') : '<div class="table-meta">暂无系统授权路径，请在 NAS 应用设置中添加，或在上方手动添加。</div>';

        const savedEl = document.getElementById('savedRootsList');
        const saved = data.saved || [];
        savedEl.innerHTML = saved.length ? saved.map((r, idx) => `
            <div class="path-item">
                <div class="path-item-info">
                    <div class="path-item-name">${U.escapeHtml(r.name)}</div>
                    <div class="path-item-raw">${U.escapeHtml(r.path)}</div>
                </div>
                <div class="path-item-actions">
                    <span class="badge ${r.source === 'unavailable' ? 'badge-danger' : (r.writable ? 'badge-ok' : 'badge-warn')}">
                        ${r.source === 'unavailable' ? '不可访问' : (r.writable ? '可读写' : '只读')}
                    </span>
                    <button class="btn btn-ghost btn-sm" style="color:var(--danger)" data-remove-saved="${idx}">移除</button>
                </div>
            </div>
        `).join('') : '<div class="table-meta">暂无手动保存的路径</div>';

        savedEl.querySelectorAll('[data-remove-saved]').forEach(btn => {
            btn.onclick = async () => {
                const idx = Number(btn.dataset.removeSaved);
                const next = saved.filter((_, i) => i !== idx).map(x => ({ path: x.path, name: x.name }));
                await API.saveFolders(next);
                U.toast('已移除扫描路径', 'ok');
                await loadRoots();
                await refreshScansAndView();
            };
        });
    }

    async function addSavedPath() {
        const input = document.getElementById('newFolderPathInput');
        const raw = input.value.trim();
        if (!raw) {
            U.toast('请输入有效路径', 'error');
            return;
        }
        const existing = ((state.rootsData && state.rootsData.saved) || []).map(x => ({ path: x.path, name: x.name }));
        const parts = (state.rootsData?.platform === 'dsm' ? [raw] : raw.split(',')).map(s => s.trim()).filter(Boolean);
        parts.forEach(p => {
            if (!existing.some(x => x.path === p)) {
                existing.push({ path: p, name: p.split('/').filter(Boolean).pop() || p });
            }
        });
        try {
            const res = await API.saveFolders(existing);
            if (res.rejected && res.rejected.length) {
                U.toast('部分路径被拒绝: ' + res.rejected.join('；'), 'error');
            } else {
                input.value = '';
                U.toast('扫描路径已保存', 'ok');
            }
            await loadRoots();
            await refreshScansAndView();
        } catch (err) {
            U.toast(err.message, 'error');
        }
    }

    async function loadSchedule() {
        try {
            const sc = await API.getSchedule();
            document.getElementById('schedEnabled').checked = !!sc.enabled;
            document.getElementById('schedMode').value = sc.mode || 'daily';
            document.getElementById('schedHour').value = sc.hour ?? 3;
            document.getElementById('schedMinute').value = sc.minute ?? 0;
            document.getElementById('schedWeekday').value = sc.weekday ?? 0;
            document.getElementById('schedIntervalHours').value = sc.intervalHours ?? 24;
            document.getElementById('schedLastRunText').textContent = sc.lastRunAt
                ? `上次自动扫描：${U.formatTimeMs(sc.lastRunAt)}（状态：${sc.lastStatus || '-'}）`
                : '尚未执行过定时扫描';
            updateScheduleVisibility();
        } catch (_) {}
    }

    function updateScheduleVisibility() {
        const mode = document.getElementById('schedMode').value;
        document.getElementById('schedWeekdayWrap').classList.toggle('hidden', mode !== 'weekly');
        document.getElementById('schedTimeWrap').classList.toggle('hidden', mode === 'interval');
        document.getElementById('schedIntervalWrap').classList.toggle('hidden', mode !== 'interval');
    }

    let updatePollTimer = null;
    const FALLBACK_PROXY_PRESETS = [
        { id: 'auto', label: '自动加速（推荐 · 依次尝试可用节点并回退直连）', url: 'auto' },
        { id: 'direct', label: '直连 GitHub（不使用代理）', url: '' },
        { id: 'hk_gh_proxy_org', label: 'HK gh-proxy.org（香港节点）', url: 'https://hk.gh-proxy.org/' },
        { id: 'gh_proxy_org', label: 'gh-proxy.org（主节点）', url: 'https://gh-proxy.org/' },
        { id: 'cdn_gh_proxy_org', label: 'CDN gh-proxy.org（CDN 节点）', url: 'https://cdn.gh-proxy.org/' },
        { id: 'hk_gh_proxy_com', label: 'HK gh-proxy.com（香港备用）', url: 'https://hk.gh-proxy.com/' },
        { id: 'gh_proxy_com', label: 'gh-proxy.com（备用节点）', url: 'https://gh-proxy.com/' },
        { id: 'tvv_tw', label: 'tvv.tw（公益节点）', url: 'https://tvv.tw/' },
        { id: 'gh_ddlc_top', label: 'gh.ddlc.top（公益节点）', url: 'https://gh.ddlc.top/' },
        { id: 'ghfile_geekertao', label: 'ghfile.geekertao.top（公益节点）', url: 'https://ghfile.geekertao.top/' }
    ];
    let updateProxyPresets = FALLBACK_PROXY_PRESETS.slice();
    const proxyLatencyMap = new Map();

    function normalizeProxyValue(val) {
        const raw = String(val || '').trim();
        if (!raw || raw.toLowerCase() === 'auto') return raw.toLowerCase();
        let next = raw;
        if (!/^https?:\/\//i.test(next)) next = 'https://' + next;
        if (!next.endsWith('/')) next += '/';
        return next;
    }

    function renderProxyPresetSelect(currentProxy) {
        const selectEl = document.getElementById('updProxyPresetSelect');
        const customWrap = document.getElementById('updCustomProxyWrap');
        const proxyInput = document.getElementById('updProxyInput');
        if (!selectEl) return;

        const normCur = normalizeProxyValue(currentProxy);
        let matchedVal = null;
        const options = updateProxyPresets.map(p => {
            const lat = proxyLatencyMap.get(p.url);
            let suffix = '';
            if (lat) {
                suffix = lat.ok ? ` · ${lat.latencyMs}ms` : ' · 超时';
            }
            if (matchedVal === null && normalizeProxyValue(p.url) === normCur) {
                matchedVal = p.url;
            }
            return `<option value="${U.escapeHtml(p.url)}">${U.escapeHtml(p.label + suffix)}</option>`;
        });
        options.push('<option value="__custom__">自定义代理地址...</option>');
        selectEl.innerHTML = options.join('');

        if (matchedVal !== null) {
            selectEl.value = matchedVal;
            if (customWrap) customWrap.classList.add('hidden');
            if (proxyInput) proxyInput.value = matchedVal;
        } else {
            selectEl.value = '__custom__';
            if (customWrap) customWrap.classList.remove('hidden');
            if (proxyInput) proxyInput.value = currentProxy || '';
        }
    }

    function getSelectedProxyPrefix() {
        const selectEl = document.getElementById('updProxyPresetSelect');
        const proxyInput = document.getElementById('updProxyInput');
        if (!selectEl) return (proxyInput?.value || '').trim();
        if (selectEl.value === '__custom__') return (proxyInput?.value || '').trim();
        return selectEl.value;
    }

    async function loadUpdateStatus(syncForm = true) {
        const res = await API.getUpdateStatus();
        renderUpdatePanel(res, syncForm);
        return res;
    }

    function renderUpdatePanel(res, syncForm = true) {
        if (!res) return;
        const cfg = res.config || {};
        const st = res.status || {};
        if (Array.isArray(res.proxyPresets) && res.proxyPresets.length) {
            updateProxyPresets = res.proxyPresets;
        }

        if (syncForm) {
            const autoEl = document.getElementById('updAutoCheck');
            const repoEl = document.getElementById('updRepoInput');
            if (autoEl) autoEl.checked = cfg.autoCheck !== false;
            if (repoEl) repoEl.value = cfg.repo || 'Danborad/spacemap';
            renderProxyPresetSelect(cfg.proxyPrefix || '');
        } else if (document.getElementById('updProxyPresetSelect') && !document.getElementById('updProxyPresetSelect').options.length) {
            renderProxyPresetSelect(cfg.proxyPrefix || '');
        }

        const badge = document.getElementById('updateStateBadge');
        const navDot = document.getElementById('navUpdateDot');
        const curEl = document.getElementById('updateCurVerText');
        const latestEl = document.getElementById('updateLatestVerText');
        const envEl = document.getElementById('updateEnvText');
        const tipEl = document.getElementById('updateTipText');
        const notesEl = document.getElementById('updateNotesBox');
        const progWrap = document.getElementById('updateProgressWrap');
        const progBar = document.getElementById('updateProgressBar');
        const progText = document.getElementById('updateProgressText');
        const applyBtn = document.getElementById('applyUpdateBtn');
        const cancelBtn = document.getElementById('cancelUpdateBtn');
        const checkBtn = document.getElementById('checkUpdateBtn');
        const linkBtn = document.getElementById('releaseLinkBtn');
        const ugosDirWrap = document.getElementById('ugosDownloadDirWrap');
        const ugosDirSelect = document.getElementById('ugosDownloadDirSelect');
        const openDownloadedDirBtn = document.getElementById('openDownloadedDirBtn');
        const openAppCenterBtn = document.getElementById('openAppCenterBtn');

        if (!badge) return;

        curEl.textContent = st.currentVersion ? `v${st.currentVersion}` : '-';
        if (st.latestVersion) {
            latestEl.textContent = `v${st.latestVersion}`;
        } else if (st.state === 'up_to_date') {
            latestEl.textContent = '暂无线上 Release';
        } else if (st.state === 'error') {
            latestEl.textContent = '获取失败';
        } else {
            latestEl.textContent = '待检查';
        }
        envEl.textContent = `${st.platformLabel || st.platform || '-'} / linux-${st.arch || '-'}`;
        tipEl.textContent = st.message || st.selfUpdateTip || '';

        const repoLinkEl = document.getElementById('updateRepoLink');
        if (repoLinkEl) {
            const fallbackRepoUrl = cfg.repo && !/^https?:\/\//i.test(cfg.repo)
                ? `https://github.com/${cfg.repo.replace(/^\/+|\/+$/g, '')}`
                : (cfg.repo || 'https://github.com/Danborad/spacemap');
            const repoUrl = st.repoUrl || fallbackRepoUrl;
            repoLinkEl.href = repoUrl;
            repoLinkEl.textContent = repoUrl;
        }

        const stateLabels = {
            idle: ['待检查', 'badge-neutral'],
            checking: ['检查中...', 'badge-warn'],
            available: ['有新版本', 'badge-warn'],
            up_to_date: ['已是最新', 'badge-ok'],
            downloading: ['下载中', 'badge-warn'],
            verifying: ['校验中', 'badge-warn'],
            restarting: ['重启中', 'badge-warn'],
            downloaded: ['安装包已就绪', 'badge-ok'],
            error: ['检查/更新异常', 'badge-danger']
        };
        const [stText, stCls] = stateLabels[st.state] || [st.state || '未知', 'badge-neutral'];
        badge.className = `badge ${stCls}`;
        badge.textContent = stText;

        if (navDot) {
            navDot.classList.toggle('hidden', !st.hasUpdate);
        }

        if (st.releaseNotes && st.releaseNotes.trim()) {
            notesEl.textContent = st.releaseNotes.trim();
            notesEl.classList.remove('hidden');
        } else {
            notesEl.classList.add('hidden');
        }

        if (st.releaseUrl) {
            linkBtn.href = st.releaseUrl;
            linkBtn.classList.remove('hidden');
        } else {
            linkBtn.classList.add('hidden');
        }

        const inProgress = st.state === 'downloading' || st.state === 'verifying' || st.state === 'restarting';
        checkBtn.disabled = inProgress || st.state === 'checking';
        if (cancelBtn) {
            cancelBtn.classList.toggle('hidden', st.state !== 'downloading');
            if (st.state !== 'downloading') {
                cancelBtn.disabled = false;
                cancelBtn.textContent = '取消下载';
            }
        }

        if (inProgress) {
            progWrap.classList.remove('hidden');
            progBar.style.width = `${st.progressPct || 0}%`;
            const dlInfo = st.totalBytes > 0
                ? `${U.formatBytes(st.downloaded || 0)} / ${U.formatBytes(st.totalBytes)} (${st.progressPct || 0}%)`
                : `${U.formatBytes(st.downloaded || 0)}`;
            const speedInfo = st.downloadSpeed > 0 ? ` · ${U.formatBytes(st.downloadSpeed)}/s` : '';
            progText.textContent = `${st.message || stText} · ${dlInfo}${speedInfo}`;
        } else {
            progWrap.classList.add('hidden');
        }

        const isUGOSPackageMode = (st.platform === 'ugos' && !st.canSelfUpdate && !!st.hasUpdate && !!st.packageDownloadUrl);
        const writableRoots = ((state.rootsData && state.rootsData.authorized) || []).filter(r => r && r.writable);

        if (ugosDirWrap && ugosDirSelect) {
            if (isUGOSPackageMode) {
                ugosDirWrap.classList.remove('hidden');
                const prevVal = ugosDirSelect.value;
                if (writableRoots.length) {
                    ugosDirSelect.innerHTML = writableRoots.map(r =>
                        `<option value="${U.escapeHtml(r.path)}">${U.escapeHtml(r.name)} (${U.escapeHtml(r.path)})</option>`
                    ).join('');
                    if (prevVal && writableRoots.some(r => r.path === prevVal)) {
                        ugosDirSelect.value = prevVal;
                    } else if (state.selectedRootPath && writableRoots.some(r => r.path === state.selectedRootPath)) {
                        ugosDirSelect.value = state.selectedRootPath;
                    }
                    ugosDirSelect.disabled = inProgress;
                } else {
                    ugosDirSelect.innerHTML = '<option value="">暂无可写入的已授权共享目录</option>';
                    ugosDirSelect.disabled = true;
                }
            } else {
                ugosDirWrap.classList.add('hidden');
            }
        }

        if (st.platform === 'dsm') {
            applyBtn.classList.toggle('hidden', !st.hasUpdate);
            applyBtn.disabled = !st.packageDownloadUrl;
            applyBtn.title = st.selfUpdateTip || '';
            applyBtn.textContent = st.packageDownloadUrl ? '下载群晖安装包 (.spk)' : '暂无匹配安装包';
        } else if (isUGOSPackageMode) {
            const canDownloadPkg = writableRoots.length > 0;
            applyBtn.classList.remove('hidden');
            applyBtn.disabled = inProgress || !canDownloadPkg;
            if (!canDownloadPkg) {
                applyBtn.title = '请先在绿联应用配置中为至少一个文件夹授予读写权限';
                applyBtn.textContent = '无读写目录（无法保存）';
            } else if (inProgress) {
                applyBtn.title = '';
                applyBtn.textContent = '正在下载 .upk...';
            } else if (st.state === 'downloaded') {
                applyBtn.title = '';
                applyBtn.textContent = '重新下载 .upk';
            } else {
                applyBtn.title = '';
                applyBtn.textContent = `下载 v${st.latestVersion || ''} 安装包 (.upk)`;
            }
        } else {
            const canApply = !!(st.hasUpdate && st.canSelfUpdate && st.downloadUrl);
            applyBtn.classList.toggle('hidden', !st.hasUpdate);
            applyBtn.disabled = inProgress || !canApply;
            if (!st.canSelfUpdate && st.hasUpdate) {
                applyBtn.title = st.selfUpdateTip || '当前环境不支持直接替换二进制';
                applyBtn.textContent = st.platform === 'docker' ? '请更新 Docker 镜像' : '请手动覆盖安装';
            } else if (!st.downloadUrl && st.hasUpdate) {
                applyBtn.title = `未找到 ${st.assetName || ''} 资产`;
                applyBtn.textContent = '暂无匹配安装包';
            } else {
                applyBtn.title = '';
                applyBtn.textContent = inProgress ? '正在更新...' : `一键更新至 v${st.latestVersion || ''}`;
            }
        }

        if (st.platform === 'ugos' && st.state === 'downloaded' && st.downloadedPackagePath) {
            tipEl.textContent = `已保存至 ${st.downloadedPackagePath}（SHA-256 校验通过），请在绿联「应用中心 → 手动安装 → 从 NAS 选择」覆盖安装。`;
            if (openDownloadedDirBtn) {
                openDownloadedDirBtn.classList.remove('hidden');
                openDownloadedDirBtn.onclick = () => openInUGOSFileManager(parentDirPath(st.downloadedPackagePath));
            }
            if (openAppCenterBtn) {
                openAppCenterBtn.classList.remove('hidden');
                openAppCenterBtn.onclick = async () => {
                    const bridge = window.UGOSBridge;
                    if (bridge && typeof bridge.openAppCenter === 'function' && await bridge.openAppCenter()) {
                        return;
                    }
                    U.toast('请在绿联桌面打开「应用中心 → 手动安装 → 从 NAS 选择」安装刚下载的 .upk', 'info');
                };
            }
        } else {
            if (openDownloadedDirBtn) {
                openDownloadedDirBtn.classList.add('hidden');
                openDownloadedDirBtn.onclick = null;
            }
            if (openAppCenterBtn) {
                openAppCenterBtn.classList.add('hidden');
                openAppCenterBtn.onclick = null;
            }
        }
    }

    async function triggerCheckUpdate() {
        const btn = document.getElementById('checkUpdateBtn');
        btn.disabled = true;
        btn.textContent = '检查中...';
        try {
            const res = await API.checkUpdate();
            renderUpdatePanel(res, false);
            const st = res.status || {};
            if (st.hasUpdate) {
                U.toast(`发现新版本 v${st.latestVersion}`, 'ok');
            } else {
                U.toast(`当前已是最新版本 v${st.currentVersion}`, 'info');
            }
        } catch (err) {
            await loadUpdateStatus(false).catch(() => {});
            U.toast('检查更新失败: ' + err.message, 'error');
        } finally {
            btn.disabled = false;
            btn.textContent = '检查更新';
        }
    }

    async function triggerApplyUpdate() {
        const curRes = await loadUpdateStatus(false).catch(() => null);
        const st = curRes && curRes.status ? curRes.status : {};
        if (st.platform === 'dsm') {
            if (st.hasUpdate && /^https:\/\//i.test(st.packageDownloadUrl || '')) {
                window.location.assign(st.packageDownloadUrl);
            }
            return;
        }
        if (st.platform === 'ugos' && !st.canSelfUpdate && st.packageDownloadUrl) {
            const targetDir = document.getElementById('ugosDownloadDirSelect')?.value || '';
            try {
                const res = await API.downloadUpdatePackage(targetDir);
                renderUpdatePanel({ config: curRes?.config, status: res.status }, false);
                startUGOSPackageDownloadPolling();
            } catch (err) {
                U.toast('启动下载失败: ' + err.message, 'error');
            }
            return;
        }

        const ok = await U.confirmDialog({
            title: `升级到 SpaceMap v${st.latestVersion || ''}`,
            desc: '将下载对应架构二进制并校验 SHA-256，校验通过后自动热重启服务（约 2~5 秒，原存储空间权限与扫描数据完整保留）。确定立即更新吗？',
            okText: '立即更新并重启'
        });
        if (!ok) return;

        try {
            const res = await API.applyUpdate();
            renderUpdatePanel({ config: curRes?.config, status: res.status }, false);
            startUpdateProgressPolling(st.latestVersion || '');
        } catch (err) {
            U.toast('启动更新失败: ' + err.message, 'error');
        }
    }

    function startUGOSPackageDownloadPolling() {
        if (updatePollTimer) clearInterval(updatePollTimer);
        let rounds = 0;
        updatePollTimer = setInterval(async () => {
            rounds++;
            if (rounds > 400) {
                clearInterval(updatePollTimer);
                updatePollTimer = null;
                U.toast('下载状态轮询超时，请稍后重新检查', 'error');
                return;
            }
            try {
                const res = await API.getUpdateStatus();
                renderUpdatePanel(res, false);
                const st = res.status || {};
                if (st.state === 'downloaded') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                    U.toast(`安装包已就绪：${st.downloadedPackagePath || st.packageAssetName}`, 'ok');
                } else if (st.state === 'available' || st.state === 'idle') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                } else if (st.state === 'error') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                    U.toast('下载失败: ' + (st.message || '未知错误'), 'error');
                }
            } catch (_) {}
        }, 500);
    }

    function startUpdateProgressPolling(targetVer) {
        if (updatePollTimer) clearInterval(updatePollTimer);
        let sawRestarting = false;
        let rounds = 0;

        updatePollTimer = setInterval(async () => {
            rounds++;
            if (rounds > 180) {
                clearInterval(updatePollTimer);
                updatePollTimer = null;
                U.toast('等待服务恢复超时，请手动刷新页面', 'error');
                return;
            }
            try {
                if (sawRestarting) {
                    const env = await API.env();
                    if (env && env.version) {
                        clearInterval(updatePollTimer);
                        updatePollTimer = null;
                        U.toast(`已成功更新至 v${env.version}，即将刷新页面...`, 'ok');
                        setTimeout(() => window.location.reload(), 600);
                    }
                    return;
                }

                const res = await API.getUpdateStatus();
                renderUpdatePanel(res, false);
                const st = res.status || {};
                if (st.state === 'restarting') {
                    sawRestarting = true;
                } else if (st.state === 'available' || st.state === 'idle') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                } else if (st.state === 'error') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                    U.toast('更新失败: ' + (st.message || '未知错误'), 'error');
                }
            } catch (_) {
                // 服务重启期间端口短暂关闭，继续探测 /api/env
                sawRestarting = true;
                try {
                    const env = await API.env();
                    if (env && (!targetVer || env.version === targetVer)) {
                        clearInterval(updatePollTimer);
                        updatePollTimer = null;
                        U.toast(`已成功更新至 v${env.version}，即将刷新页面...`, 'ok');
                        setTimeout(() => window.location.reload(), 600);
                    }
                } catch (_) {}
            }
        }, 700);
    }

    async function openFileDetails(filePath) {
        try {
            const d = await API.fileDetails(filePath);
            const dirPath = parentDirPath(d.path);
            const dirSmb = buildSmbPaths(dirPath);
            const fileSmb = buildSmbPaths(d.path);
            const isUGOS = state.rootsData && state.rootsData.platform === 'ugos';
            const body = document.getElementById('detailModalBody');
            body.innerHTML = `
                <div class="detail-row"><div class="detail-label">文件名</div><div class="detail-val"><strong>${U.escapeHtml(d.name)}</strong></div></div>
                <div class="detail-row"><div class="detail-label">完整路径</div><div class="detail-val">${U.escapeHtml(d.path)} <button class="btn btn-ghost btn-sm" data-copy-val="${U.escapeHtml(d.path)}">复制</button>${isUGOS && dirPath ? ' <button class="btn btn-ghost btn-sm" id="detailOpenFileMgrBtn">打开所在目录</button>' : ''}</div></div>
                ${dirSmb ? `<div class="detail-row"><div class="detail-label">目录 SMB</div><div class="detail-val">${U.escapeHtml(dirSmb.preferred)} <button class="btn btn-ghost btn-sm" data-copy-val="${U.escapeHtml(dirSmb.preferred)}">复制文件夹</button></div></div>` : ''}
                ${fileSmb ? `<div class="detail-row"><div class="detail-label">Win SMB</div><div class="detail-val">${U.escapeHtml(fileSmb.win)} <button class="btn btn-ghost btn-sm" data-copy-val="${U.escapeHtml(fileSmb.win)}">复制</button></div></div>` : ''}
                ${fileSmb ? `<div class="detail-row"><div class="detail-label">Mac SMB</div><div class="detail-val">${U.escapeHtml(fileSmb.mac)} <button class="btn btn-ghost btn-sm" data-copy-val="${U.escapeHtml(fileSmb.mac)}">复制</button></div></div>` : ''}
                <div class="detail-row"><div class="detail-label">文件大小</div><div class="detail-val">${U.formatBytes(d.size)} (${d.size.toLocaleString()} B)</div></div>
                <div class="detail-row"><div class="detail-label">文件类型</div><div class="detail-val">${U.escapeHtml(U.typeLabel(d.type))} (${U.escapeHtml(d.ext || '-')})</div></div>
                <div class="detail-row"><div class="detail-label">MIME 类型</div><div class="detail-val">${U.escapeHtml(d.mimeType)}</div></div>
                <div class="detail-row"><div class="detail-label">修改时间</div><div class="detail-val">${U.formatTimeSec(d.modified)}</div></div>
                <div class="detail-row"><div class="detail-label">权限状态</div><div class="detail-val">${d.writable ? '可读写' : '只读 / 无写权限'}</div></div>
            `;
            body.querySelectorAll('[data-copy-val]').forEach(btn => {
                btn.onclick = async () => {
                    const val = btn.dataset.copyVal;
                    const ok = await U.copyText(val);
                    U.toast(ok ? `已复制：${val}` : `复制失败：${val}`, ok ? 'ok' : 'error');
                };
            });
            const detailOpenBtn = document.getElementById('detailOpenFileMgrBtn');
            if (detailOpenBtn && dirPath) {
                detailOpenBtn.onclick = () => openInUGOSFileManager(dirPath);
            }
            document.getElementById('detailModal').classList.remove('hidden');
        } catch (err) {
            U.toast('获取详情失败: ' + err.message, 'error');
        }
    }

    async function confirmAndDelete(paths, duplicates = false) {
        if (!paths || !paths.length) return;
        if (state.dupOperation || linkBusy()) {
            U.toast('请等待当前复核完成', 'info');
            return;
        }
        if (!state.writable) {
            U.toast('当前扫描路径为只读挂载或无写入权限，无法删除文件', 'error');
            return;
        }
        const scanId = state.currentScanId;
        const groups = [];
        let items = paths;
        let desc = '文件将从 NAS 永久删除，无法从回收站恢复。请核对下方文件清单。';
        if (duplicates) {
            if (state.wasDupScanning) {
                U.toast('请等待当前查重或清理操作完成', 'info');
                return;
            }
            const selected = new Set(paths);
            items = [];
            for (const group of state.dupReport?.groups || []) {
                const targets = group.files.filter(f => selected.has(f.path)).map(f => f.path);
                if (!targets.length) continue;
                const keeper = group.files.find(f => !selected.has(f.path));
                if (!keeper) {
                    U.toast('每组至少保留一个副本，请取消勾选要保留的文件', 'error');
                    return;
                }
                groups.push({ source: keeper.path, targets, hash: group.hash });
                targets.forEach(t => items.push(`删除 ${t}  →  保留 ${keeper.path}`));
            }
            if (items.length !== paths.length || state.dupReport?.scanId !== scanId) {
                U.toast('查重结果已失效，请重新查重', 'error');
                return;
            }
            desc = '系统会将每个选中的文件与保留副本逐字节比对，只删除内容一致的副本。删除后无法恢复，大文件复核可能需要较长时间。';
        }
        const ok = await U.confirmDialog({
            title: `永久删除 ${paths.length} 个文件`,
            desc,
            items,
            okText: duplicates ? `复核并删除 (${paths.length})` : `确认永久删除 (${paths.length})`
        });
        if (!ok || scanId !== state.currentScanId || state.dupOperation || linkBusy()) return;

        try {
            const res = duplicates
                ? await API.deleteDuplicates(scanId, groups, startDupOperation('正在逐字节复核并删除副本…'))
                : await API.deleteFiles(paths);
            const okCount = (res.deleted || []).length;
            const failCount = (res.failed || []).length;
            if (okCount > 0) {
                U.toast(`成功删除 ${okCount} 个文件` + (failCount ? `，失败 ${failCount} 个，${res.failed[0].error}` : ''), failCount ? 'info' : 'ok');
                (res.deleted || []).forEach(p => {
                    state.inspectorSelected.delete(p);
                    state.largeSelected.delete(p);
                    state.dupSelected.delete(p);
                    state.coldSelected.delete(p);
                });
                if (state.currentScanId) {
                    await loadScanSnapshot(state.currentScanId);
                }
            } else {
                const reason = res.failed && res.failed[0] ? res.failed[0].error : '未知错误';
                U.toast('删除失败: ' + reason, 'error');
            }
        } catch (err) {
            if (duplicates && err.name === 'AbortError') await handleDupInterruption(scanId);
            else U.toast('删除请求失败: ' + err.message, 'error');
        } finally {
            if (duplicates) endDupOperation();
        }
    }

    function updateBulkBtn(btnId, set) {
        const btn = document.getElementById(btnId);
        if (!btn) return;
        const n = set.size;
        btn.classList.toggle('hidden', n === 0 || !state.writable);
        btn.textContent = `删除选中 (${n})`;
    }

    async function syncScanStatusOnce() {
        const snap = await API.scanStatus();
        if (snap) {
            handleProgressSnapshot(snap);
        }
    }

    function stopScanPolling() {
        if (state.scanPollTimer) {
            clearInterval(state.scanPollTimer);
            state.scanPollTimer = null;
        }
    }

    function ensureScanPolling() {
        if (state.scanPollTimer) return;
        state.scanPollTimer = setInterval(async () => {
            if (Date.now() - state.lastSseAt < 1500) {
                return;
            }
            try {
                const snap = await API.scanStatus();
                if (snap) {
                    handleProgressSnapshot(snap);
                }
            } catch (_) {}
        }, 600);
    }

    function connectSSE() {
        if (state.eventSource) {
            state.eventSource.close();
        }
        const es = new EventSource(API.apiURL('/api/scan/events'), {withCredentials: !!API.dsmOrigin});
        state.eventSource = es;
        es.addEventListener('progress', ev => {
            try {
                state.lastSseAt = Date.now();
                handleProgressSnapshot(JSON.parse(ev.data));
            } catch (_) {}
        });
        es.onerror = () => {
            if (state.wasScanning) {
                ensureScanPolling();
            }
        };
    }

    function handleProgressSnapshot(snap) {
        const banner = document.getElementById('scanProgressBanner');
        const scanBtn = document.getElementById('scanNowBtn');
        const heroScanBtn = document.getElementById('heroStartScanBtn');

        if (snap && snap.running) {
            state.wasScanning = true;
            state.scanningRootPath = snap.rootPath || state.selectedRootPath || null;
            state.liveScanSnap = snap;
            updateScanWarningBanner();
            if (isScanningSelectedRoot() && state.overviewData) {
                renderOverviewKPIAndSegments();
                updatePageHeader();
            }
            banner.classList.remove('hidden');
            scanBtn.disabled = true;
            if (heroScanBtn) {
                heroScanBtn.disabled = true;
                heroScanBtn.textContent = '扫描进行中...';
            }
            const filesCount = Number(snap.scannedFiles) || 0;
            const foldersCount = Number(snap.scannedFolders) || 0;
            const uniqueBytes = Number(snap.uniqueSize) || 0;
            const elapsedMs = Number(snap.elapsedMs) || 0;
            document.getElementById('scanProgRoot').textContent = snap.rootPath || '';
            document.getElementById('scanProgStats').textContent =
                `已扫描 ${filesCount.toLocaleString()} 文件 · ${foldersCount.toLocaleString()} 目录 · ${U.formatBytes(uniqueBytes)} · ${U.formatDuration(elapsedMs)}`;
            document.getElementById('scanProgPath').textContent = snap.currentPath || '正在扫描...';
            ensureScanPolling();
        } else {
            stopScanPolling();
            banner.classList.add('hidden');
            scanBtn.disabled = !!linkBusy();
            if (heroScanBtn) {
                heroScanBtn.disabled = false;
                heroScanBtn.textContent = '立即开始首次扫描';
            }
            state.scanningRootPath = null;
            state.liveScanSnap = null;
            if (state.wasScanning && snap && snap.scanId) {
                state.wasScanning = false;
                if (snap.status === 'completed') {
                    const skippedTotal = (Number(snap.skippedDirs) || 0) + (Number(snap.skippedSymlinks) || 0);
                    const skipNote = skippedTotal > 0 ? `（另有 ${skippedTotal} 个目录/软链被跳过，详情见页面顶部提示）` : '';
                    U.toast(`扫描完成：共 ${snap.scannedFiles.toLocaleString()} 文件，实际占用 ${U.formatBytes(snap.uniqueSize)}${skipNote}`, skippedTotal > 0 ? 'info' : 'ok');
                    refreshScansAndView();
                } else if (snap.status === 'partial') {
                    U.toast(`已取消扫描并保留部分快照：共 ${snap.scannedFiles.toLocaleString()} 文件，已统计 ${U.formatBytes(snap.uniqueSize)}`, 'ok');
                    refreshScansAndView();
                } else if (snap.status === 'cancelled') {
                    U.toast('扫描已取消，已丢弃未完成数据', 'info');
                    renderOverviewKPIAndSegments();
                    updatePageHeader();
                    updateScanWarningBanner();
                } else if (snap.status === 'failed') {
                    U.toast('扫描失败: ' + (snap.message || '未知错误'), 'error');
                    renderOverviewKPIAndSegments();
                    updatePageHeader();
                    updateScanWarningBanner();
                }
            } else if (state.wasScanning) {
                state.wasScanning = false;
                renderOverviewKPIAndSegments();
                updatePageHeader();
                updateScanWarningBanner();
            }
        }
    }

    async function startScanNow() {
        if (!state.selectedRootPath) {
            U.toast('请先选择或添加扫描路径', 'error');
            switchView('settings');
            return;
        }
        try {
            const res = await API.startScan(state.selectedRootPath);
            handleProgressSnapshot({
                running: true,
                scanId: res && res.scanId,
                rootPath: (res && res.rootPath) || state.selectedRootPath,
                scannedFiles: 0,
                scannedFolders: 0,
                scannedSize: 0,
                uniqueSize: 0,
                hardlinkSaved: 0,
                largestFileSize: 0,
                typeStats: [],
                elapsedMs: 0,
                currentPath: '正在启动扫描引擎...'
            });
            syncScanStatusOnce().catch(() => {});
            ensureScanPolling();
            U.toast('已开始扫描，正在实时统计空间占用', 'info');
        } catch (err) {
            U.toast(err.message, 'error');
        }
    }

    function switchView(name) {
        if (state.view !== name) {
            document.querySelector('.main-area').scrollTop = 0;
            window.scrollTo(0, 0);
        }
        state.view = name;
        document.querySelectorAll('.top-nav-btn').forEach(b => b.classList.toggle('active', b.dataset.view === name));
        document.querySelectorAll('.view-panel').forEach(p => p.classList.toggle('active', p.id === `view-${name}`));

        if (!state.currentScanId) {
            toggleEmptyState(true);
        } else {
            document.getElementById('emptyStateHero').classList.add('hidden');
            document.querySelector('.view-container').classList.remove('hidden');
        }
        updatePageHeader();
        if (name === 'history') {
            renderHistoryTable();
            if (state.showLinks) loadLinkHistory();
        }
        setTimeout(() => Charts.resizeAll(), 40);

        if (state.currentScanId) {
            if (name === 'largeFiles' && state.loadedLargeScanId !== state.currentScanId) {
                loadLargeFiles(1).catch(() => {});
            } else if (name === 'coldFiles' && state.loadedColdScanId !== state.currentScanId) {
                loadColdFiles(1).catch(() => {});
            } else if (name === 'duplicates') {
                syncDuplicateStatusOnce().catch(() => {});
            }
        }
    }

    function bindGlobalEvents() {
        document.querySelectorAll('.top-nav-btn').forEach(btn => {
            btn.onclick = () => switchView(btn.dataset.view);
        });
        document.querySelectorAll('.theme-btn').forEach(btn => {
            btn.onclick = () => applyTheme(btn.dataset.themeChoice);
        });

        document.getElementById('rootSelect').onchange = async (e) => {
            await selectRootPath(e.target.value);
        };
        document.getElementById('refreshRootsBtn').onclick = () => syncRootsOnFocus(true);
        document.querySelectorAll('.js-refresh-roots').forEach(btn => {
            btn.onclick = () => syncRootsOnFocus(true);
        });
        const volSheetRefreshBtn = document.getElementById('volumeSheetRefreshBtn');
        if (volSheetRefreshBtn) {
            volSheetRefreshBtn.onclick = () => syncRootsOnFocus(true);
        }
        window.addEventListener('focus', () => syncRootsOnFocus(false));
        document.getElementById('scanNowBtn').onclick = startScanNow;
        document.getElementById('heroStartScanBtn').onclick = startScanNow;
        document.getElementById('heroGoSettingsBtn').onclick = () => switchView('settings');
        document.getElementById('cancelScanBtn').onclick = () => {
            const modal = document.getElementById('cancelScanModal');
            const stats = document.getElementById('scanProgStats')?.textContent || '';
            document.getElementById('cancelScanModalDesc').textContent =
                `当前进度：${stats}。您可以选择保留已扫描到的目录与文件数据作为部分快照立即查看，或直接丢弃未完成数据。`;
            modal.classList.remove('hidden');
        };
        const submitCancelScan = async (keepPartial) => {
            document.getElementById('cancelScanModal').classList.add('hidden');
            const btn = document.getElementById('cancelScanBtn');
            const oldText = btn.textContent;
            btn.disabled = true;
            btn.textContent = keepPartial ? '正在保存...' : '正在取消...';
            try {
                await API.cancelScan(keepPartial);
                syncScanStatusOnce().catch(() => {});
                ensureScanPolling();
            } catch (err) {
                U.toast(err.message || '取消失败', 'error');
            } finally {
                btn.disabled = false;
                btn.textContent = oldText;
            }
        };
        document.getElementById('cancelScanContinueBtn').onclick = () => {
            document.getElementById('cancelScanModal').classList.add('hidden');
        };
        document.getElementById('cancelScanDiscardBtn').onclick = () => submitCancelScan(false);
        document.getElementById('cancelScanKeepBtn').onclick = () => submitCancelScan(true);

        document.getElementById('exportCsvBtn').onclick = () => {
            if (!state.currentScanId) return U.toast('请先执行扫描', 'info');
            window.location.href = API.apiURL(`/api/scans/${state.currentScanId}/export?format=csv`);
        };
        document.getElementById('exportJsonBtn').onclick = () => {
            if (!state.currentScanId) return U.toast('请先执行扫描', 'info');
            window.location.href = API.apiURL(`/api/scans/${state.currentScanId}/export?format=json`);
        };

        // 树图 / 排行 & 面包屑
        document.getElementById('explorerUpBtn').onclick = navigateUpExplorer;
        document.getElementById('overviewChartMode').querySelectorAll('.seg-btn').forEach(btn => {
            btn.onclick = () => {
                state.chartMode = btn.dataset.mode;
                document.getElementById('overviewChartMode').querySelectorAll('.seg-btn').forEach(b => b.classList.toggle('active', b === btn));
                renderExplorerChart();
            };
        });
        document.getElementById('explorerTopLimit').onchange = (e) => {
            state.topLimit = Number(e.target.value) || 20;
            renderExplorerChart();
        };

        document.getElementById('inspectorSelectAll').onchange = (e) => {
            document.querySelectorAll('#inspectorList .ins-cb').forEach(cb => {
                cb.checked = e.target.checked;
                if (e.target.checked) state.inspectorSelected.add(cb.dataset.path);
                else state.inspectorSelected.delete(cb.dataset.path);
            });
            updateBulkBtn('inspectorBulkDeleteBtn', state.inspectorSelected);
        };
        document.getElementById('inspectorBulkDeleteBtn').onclick = () => confirmAndDelete(Array.from(state.inspectorSelected));

        // 大文件
        document.getElementById('fileFilterBtn').onclick = () => loadLargeFiles(1);
        document.getElementById('fileSearchInput').onkeydown = (e) => { if (e.key === 'Enter') loadLargeFiles(1); };
        document.getElementById('fileTypeSelect').onchange = () => loadLargeFiles(1);
        document.getElementById('fileMinSizeSelect').onchange = () => loadLargeFiles(1);
        document.getElementById('fileSortSelect').onchange = () => loadLargeFiles(1);
        document.getElementById('largeSelectAll').onchange = (e) => {
            document.querySelectorAll('#largeFilesBody .row-cb').forEach(cb => {
                cb.checked = e.target.checked;
                if (e.target.checked) state.largeSelected.add(cb.dataset.path);
                else state.largeSelected.delete(cb.dataset.path);
            });
            updateBulkBtn('largeBulkDeleteBtn', state.largeSelected);
        };
        document.getElementById('largeBulkDeleteBtn').onclick = () => confirmAndDelete(Array.from(state.largeSelected));

        // 重复文件
        document.getElementById('runDupCheckBtn').onclick = runDuplicateCheck;
        document.getElementById('cancelDupCheckBtn').onclick = cancelDuplicateCheck;
        document.getElementById('cancelDupProgBtn').onclick = cancelDuplicateCheck;
        document.getElementById('dupSelectKeepNewestBtn').onclick = () => autoSelectDuplicateStrategy('newest');
        document.getElementById('dupSelectKeepOldestBtn').onclick = () => autoSelectDuplicateStrategy('oldest');
        document.getElementById('dupHardlinkAllBtn').onclick = () => {
            if (state.dupReport && state.dupReport.groups) {
                confirmAndHardlinkGroups(state.dupReport.groups, null);
            }
        };
        document.getElementById('dupBulkHardlinkBtn').onclick = () => {
            if (state.dupReport && state.dupReport.groups) {
                confirmAndHardlinkGroups(state.dupReport.groups, state.dupSelected);
            }
        };
        document.getElementById('dupBulkDeleteBtn').onclick = () => confirmAndDelete(Array.from(state.dupSelected), true);

        dupEl('showScanHistory').onclick = () => setHistoryMode(false);
        dupEl('showLinkHistory').onclick = () => setHistoryMode(true);
        dupEl('openLinkHistory').onclick = () => {
            dupEl('linkQuery').value = dupEl('linkFilter').value = '';
            setHistoryMode(true);
            switchView('history');
        };
        dupEl('linkQuery').oninput = () => {
            clearTimeout(historyTimer);
            historyTimer = setTimeout(loadLinkHistory, 240);
        };
        dupEl('linkFilter').onchange = () => loadLinkHistory();
        dupEl('reloadLinks').onclick = () => loadLinkHistory();
        for (const [id, delta] of [['linkPrev', -1], ['linkNext', 1]]) {
            dupEl(id).onclick = () => {
                loadLinkHistory(historyPage + delta);
                dupEl('historySwitch').scrollIntoView({block: 'start'});
            };
        }

        // 冷数据
        document.getElementById('coldRefreshBtn').onclick = () => loadColdFiles(1);
        document.getElementById('coldDaysSelect').onchange = () => loadColdFiles(1);
        document.getElementById('coldMinSizeSelect').onchange = () => loadColdFiles(1);
        document.getElementById('coldSelectAll').onchange = (e) => {
            document.querySelectorAll('#coldFilesBody .row-cb').forEach(cb => {
                cb.checked = e.target.checked;
                if (e.target.checked) state.coldSelected.add(cb.dataset.path);
                else state.coldSelected.delete(cb.dataset.path);
            });
            updateBulkBtn('coldBulkDeleteBtn', state.coldSelected);
        };
        document.getElementById('coldBulkDeleteBtn').onclick = () => confirmAndDelete(Array.from(state.coldSelected));

        // 设置页
        document.getElementById('addFolderPathBtn').onclick = addSavedPath;
        document.getElementById('newFolderPathInput').onkeydown = e => {
            if (e.key === 'Enter' && !e.isComposing) addSavedPath();
        };
        document.getElementById('schedMode').onchange = updateScheduleVisibility;
        document.getElementById('scheduleForm').onsubmit = async (e) => {
            e.preventDefault();
            try {
                await API.saveSchedule({
                    enabled: document.getElementById('schedEnabled').checked,
                    mode: document.getElementById('schedMode').value,
                    hour: Number(document.getElementById('schedHour').value),
                    minute: Number(document.getElementById('schedMinute').value),
                    weekday: Number(document.getElementById('schedWeekday').value),
                    intervalHours: Number(document.getElementById('schedIntervalHours').value),
                    paths: []
                });
                U.toast('定时扫描计划已保存', 'ok');
                await loadSchedule();
            } catch (err) {
                U.toast('保存失败: ' + err.message, 'error');
            }
        };

        document.getElementById('loginForm').onsubmit = async (e) => {
            e.preventDefault();
            const pwd = document.getElementById('loginPasswordInput').value;
            try {
                await API.login(pwd);
                document.getElementById('loginModal').classList.add('hidden');
                document.getElementById('loginPasswordInput').value = '';
                await bootAppData();
            } catch (err) {
                U.toast(err.message || '密码错误', 'error');
            }
        };

        document.getElementById('passwordForm').onsubmit = async (e) => {
            e.preventDefault();
            const oldPwd = document.getElementById('oldPwdInput').value;
            const newPwd = document.getElementById('newPwdInput').value;
            const confirmPwd = document.getElementById('confirmPwdInput').value;
            if (newPwd !== confirmPwd) {
                U.toast('两次输入的新密码不一致', 'error');
                return;
            }
            try {
                const res = await API.updatePassword(oldPwd, newPwd);
                document.getElementById('oldPwdInput').value = '';
                document.getElementById('newPwdInput').value = '';
                document.getElementById('confirmPwdInput').value = '';
                document.getElementById('logoutBtn').classList.toggle('hidden', !res.hasPassword);
                U.toast(res.hasPassword ? '访问密码已更新' : '访问密码保护已关闭', 'ok');
            } catch (err) {
                U.toast(err.message, 'error');
            }
        };

        document.getElementById('logoutBtn').onclick = async () => {
            await API.logout();
            showLoginModal();
        };

        document.getElementById('appVersionBadge').onclick = () => switchView('settings');
        document.getElementById('checkUpdateBtn').onclick = () => triggerCheckUpdate();
        document.getElementById('applyUpdateBtn').onclick = () => triggerApplyUpdate();
        document.getElementById('cancelUpdateBtn').onclick = async () => {
            const btn = document.getElementById('cancelUpdateBtn');
            btn.disabled = true;
            btn.textContent = '正在取消...';
            try {
                const res = await API.cancelUpdate();
                if (updatePollTimer) {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                }
                renderUpdatePanel({ status: res.status }, false);
                U.toast('已取消下载，可切换加速代理后重试', 'info');
            } catch (err) {
                btn.disabled = false;
                btn.textContent = '取消下载';
                U.toast('取消下载失败: ' + err.message, 'error');
            }
        };
        document.getElementById('updProxyPresetSelect').onchange = async (e) => {
            const val = e.target.value;
            const customWrap = document.getElementById('updCustomProxyWrap');
            const proxyInput = document.getElementById('updProxyInput');
            if (val === '__custom__') {
                customWrap?.classList.remove('hidden');
                proxyInput?.focus();
                return;
            }
            customWrap?.classList.add('hidden');
            if (proxyInput) proxyInput.value = val;
            try {
                const res = await API.saveUpdateConfig({
                    autoCheck: document.getElementById('updAutoCheck').checked,
                    repo: document.getElementById('updRepoInput').value.trim(),
                    proxyPrefix: val
                });
                renderUpdatePanel(res, true);
                const picked = updateProxyPresets.find(p => p.url === val);
                U.toast(`已切换加速代理：${picked ? picked.label : (val || '直连')}`, 'ok');
            } catch (err) {
                U.toast('切换代理失败: ' + err.message, 'error');
            }
        };
        document.getElementById('testUpdateProxyBtn').onclick = async () => {
            const btn = document.getElementById('testUpdateProxyBtn');
            const hint = document.getElementById('updProxyTestHint');
            btn.disabled = true;
            btn.textContent = '测速中...';
            if (hint) {
                hint.classList.remove('hidden');
                hint.textContent = '正在从当前 NAS 并发探测各公开节点延迟...';
            }
            try {
                const data = await API.testUpdateProxies();
                if (Array.isArray(data.proxyPresets) && data.proxyPresets.length) {
                    updateProxyPresets = data.proxyPresets;
                }
                const results = data.results || [];
                proxyLatencyMap.clear();
                results.forEach(r => {
                    proxyLatencyMap.set(r.url, { ok: !!r.ok, latencyMs: r.latencyMs || 0 });
                });
                const okCount = results.filter(r => r.ok).length;
                const fastestUrl = data.fastestUrl || '';
                const best = results.find(r => r.url === fastestUrl && r.ok) || results.find(r => r.ok);
                if (best) {
                    const saveRes = await API.saveUpdateConfig({
                        autoCheck: document.getElementById('updAutoCheck').checked,
                        repo: document.getElementById('updRepoInput').value.trim(),
                        proxyPrefix: fastestUrl
                    });
                    renderUpdatePanel(saveRes, true);
                    if (hint) {
                        hint.textContent = `测速完成（${okCount}/${results.length} 可用），已自动切换最快节点：${best.label} (${best.latencyMs}ms)`;
                    }
                    U.toast(`已自动切换最快节点：${best.label} (${best.latencyMs}ms)`, 'ok');
                } else {
                    renderProxyPresetSelect(getSelectedProxyPrefix());
                    if (hint) hint.textContent = `测速完成：${results.length} 个节点均暂不可达，请稍后重试或输入自定义代理。`;
                    U.toast('所有预设节点暂不可达，请稍后重试', 'error');
                }
            } catch (err) {
                if (hint) hint.textContent = '测速失败: ' + err.message;
                U.toast('测速失败: ' + err.message, 'error');
            } finally {
                btn.disabled = false;
                btn.textContent = '测速优选';
            }
        };
        document.getElementById('updateConfigForm').onsubmit = async (e) => {
            e.preventDefault();
            try {
                const res = await API.saveUpdateConfig({
                    autoCheck: document.getElementById('updAutoCheck').checked,
                    repo: document.getElementById('updRepoInput').value.trim(),
                    proxyPrefix: getSelectedProxyPrefix()
                });
                renderUpdatePanel(res, true);
                U.toast('更新设置已保存', 'ok');
            } catch (err) {
                U.toast('保存更新设置失败: ' + err.message, 'error');
            }
        };

        document.querySelectorAll('[data-close-modal]').forEach(el => {
            el.onclick = () => document.getElementById(el.dataset.closeModal).classList.add('hidden');
        });

        document.addEventListener('keydown', e => {
            if (e.key !== 'Escape') return;
            const modal = document.querySelector('.modal:not(.hidden)') || document.querySelector('.sheet-backdrop:not(.hidden)');
            modal?.querySelector('[data-close-modal]')?.click();
        });
        window.addEventListener('resize', () => Charts.resizeAll());
    }
})();
