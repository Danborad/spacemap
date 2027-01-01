window.SpaceAPI = (function() {
    let onUnauthorizedHandler = null;
    // Only the DSM desktop copy carries this marker. Other NAS gateways keep
    // their relative URLs, including installations mounted under a prefix.
    const dsmPort = document.documentElement.dataset.dsmPort;
    const dsmOrigin = dsmPort ? 'http://' + location.hostname + ':' + dsmPort : '';
    const credentials = dsmOrigin ? 'include' : 'same-origin';
    const apiURL = path => (dsmOrigin || '.') + path;

    function setUnauthorizedHandler(fn) {
        onUnauthorizedHandler = fn;
    }

    async function request(url, options = {}) {
        const reqUrl = apiURL(url);
        const res = await fetch(reqUrl, {
            credentials,
            headers: {
                'Content-Type': 'application/json',
                ...(options.headers || {})
            },
            ...options
        });

        let body = null;
        try {
            body = await res.json();
        } catch (_) {
            body = null;
        }

        if (res.status === 401 && onUnauthorizedHandler) {
            onUnauthorizedHandler();
        }

        if (!res.ok || (body && body.success === false)) {
            const msg = (body && body.error) || `请求失败 (${res.status})`;
            const err = new Error(msg);
            err.status = res.status;
            throw err;
        }
        return body ? body.data : null;
    }

    return {
        setUnauthorizedHandler,
        apiURL,
        dsmOrigin,
        env: options => request('/api/env', options),
        authStatus: async () => {
            const res = await fetch(apiURL('/api/auth/status'), { credentials });
            return res.json();
        },
        login: (password) => request('/api/auth/login', {
            method: 'POST',
            body: JSON.stringify({ password })
        }),
        logout: () => request('/api/auth/logout', { method: 'POST', body: '{}' }),
        updatePassword: (oldPassword, newPassword) => request('/api/auth/password', {
            method: 'POST',
            body: JSON.stringify({ oldPassword, newPassword })
        }),
        getRoots: () => request('/api/roots'),
        saveFolders: (folders) => request('/api/saved-folders', {
            method: 'POST',
            body: JSON.stringify({ folders })
        }),
        getSchedule: () => request('/api/schedule'),
        saveSchedule: (cfg) => request('/api/schedule', {
            method: 'POST',
            body: JSON.stringify(cfg)
        }),
        startScan: (path) => request('/api/scan/start', {
            method: 'POST',
            body: JSON.stringify({ path })
        }),
        cancelScan: (keepPartial = false) => request('/api/scan/cancel', {
            method: 'POST',
            body: JSON.stringify({ keepPartial: !!keepPartial })
        }),
        scanStatus: () => request('/api/scan/status'),
        listScans: (rootPath = '', limit = 50) => {
            const qs = new URLSearchParams();
            if (rootPath) qs.set('rootPath', rootPath);
            qs.set('limit', String(limit));
            return request(`/api/scans?${qs.toString()}`);
        },
        deleteScan: (id) => request(`/api/scans/${id}`, { method: 'DELETE' }),
        scanOverview: (id) => request(`/api/scans/${id}/overview`),
        scanChildren: (id, dirPath, limit = 200) => {
            const qs = new URLSearchParams({ path: dirPath || '', limit: String(limit) });
            return request(`/api/scans/${id}/children?${qs.toString()}`);
        },
        scanFiles: (id, params) => {
            const qs = new URLSearchParams();
            Object.entries(params || {}).forEach(([k, v]) => {
                if (v !== undefined && v !== null && v !== '') qs.set(k, String(v));
            });
            return request(`/api/scans/${id}/files?${qs.toString()}`);
        },
        coldFiles: (id, params) => {
            const qs = new URLSearchParams();
            Object.entries(params || {}).forEach(([k, v]) => {
                if (v !== undefined && v !== null && v !== '') qs.set(k, String(v));
            });
            return request(`/api/scans/${id}/cold-files?${qs.toString()}`);
        },
        findDuplicates: (id, minSize) => request(`/api/scans/${id}/duplicates`, {
            method: 'POST',
            body: JSON.stringify({ minSize })
        }),
        startDuplicates: (id, minSize, mode = 'full') => request(`/api/scans/${id}/duplicates/start`, {
            method: 'POST',
            body: JSON.stringify({ minSize, mode })
        }),
        duplicatesStatus: () => request('/api/duplicates/status'),
        cancelDuplicates: () => request('/api/duplicates/cancel', {
            method: 'POST',
            body: '{}'
        }),
        fileDetails: (filePath) => request(`/api/file/details?path=${encodeURIComponent(filePath)}`),
        deleteFiles: (paths) => request('/api/files/delete', {
            method: 'POST',
            body: JSON.stringify({ paths })
        }),
        deleteDuplicates: (scanId, groups, signal) => request('/api/duplicates/delete', {
            method: 'POST',
            signal,
            body: JSON.stringify({ scanId, groups })
        }),
        startHardlinks: (scanId, groups) => request('/api/files/hardlink/start', {
            method: 'POST', body: JSON.stringify({ scanId, groups })
        }),
        hardlinkHistory: params => request('/api/files/hardlink/history?' + new URLSearchParams(params), {cache: 'no-store'}),
        hardlinkStatus: (id = '') => request('/api/files/hardlink/status?id=' + encodeURIComponent(id), { cache: 'no-store' }),
        cancelHardlinks: id => request('/api/files/hardlink/cancel', {
            method: 'POST', body: JSON.stringify({ id })
        }),
        getUpdateStatus: () => request('/api/update/status'),
        saveUpdateConfig: (cfg) => request('/api/update/config', {
            method: 'POST',
            body: JSON.stringify(cfg)
        }),
        checkUpdate: () => request('/api/update/check', { method: 'POST', body: '{}' }),
        applyUpdate: () => request('/api/update/apply', { method: 'POST', body: '{}' }),
        cancelUpdate: () => request('/api/update/cancel', { method: 'POST', body: '{}' }),
        testUpdateProxies: () => request('/api/update/test-proxies', { method: 'POST', body: '{}' }),
        downloadUpdatePackage: (targetDir = '') => request('/api/update/download-package', {
            method: 'POST',
            body: JSON.stringify({ targetDir })
        })
    };
})();
