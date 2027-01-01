// Presentation only. API calls and file operations always use the original path.
window.SpacePaths = (function () {
    function ugosPath(path) {
        return path.replace(/^\/(?:var\/packages\/[^/]+\/)?shared(?=\/(?:volume\d+|home|users|usbs|external)(?:\/|$))/, '');
    }

    function sharePath(path, roots, source) {
        let best = null;
        // A saved scan directory can sit below the share. Only names from NAS
        // discovery identify actual shares, including QNAP smb.conf aliases.
        for (const group of [roots.discovered, roots.authorized, roots.unavailable]) {
            for (const root of group || []) {
                if (root.source !== source || !root.path || !root.name || root.name.includes('/')) continue;
                if (best && best.path.length >= root.path.length) continue;
                if (path === root.path || path.startsWith(root.path + '/')) best = root;
            }
        }
        if (best) return '/' + best.name + path.slice(best.path.length);
        return source === 'auto:qnap'
            ? path.replace(/^\/share\/(?:[^/]+_DATA\/)?(?=[^/])/, '/')
            : path.replace(/^\/volume\d+(?=\/[^/])/, '');
    }

    function manager(path, roots) {
        if (!path) return '';
        switch (roots.platform) {
            case 'dsm': return sharePath(path, roots, 'dsm:shared');
            case 'qnap': return sharePath(path, roots, 'auto:qnap');
            case 'ugos': return ugosPath(path);
            // fnOS accepts original paths, including the volume and user ID.
            // Generic Linux and Docker mounts have no known NAS mapping.
            default: return path;
        }
    }

    function smb(path, roots, host) {
        if (!path || path === '/' || !host) return null;
        let network = manager(path, roots);
        if (roots.platform === 'fnos' || roots.platform === 'ugos') {
            network = network.replace(roots.platform === 'fnos'
                ? /^\/vol\d+\/\d+(?=\/[^/])/
                : /^\/volume\d+(?=\/[^/])/, '');
        }
        if (network === path && !['dsm', 'qnap'].includes(roots.platform)) {
            let best = null;
            for (const root of roots.discovered || roots.authorized || []) {
                if (!root.path || (best && root.path.length <= best.path.length)) continue;
                if (path === root.path || path.startsWith(root.path + '/')) best = root;
            }
            if (best && best.path !== '/') {
                network = '/' + best.path.split('/').pop() + path.slice(best.path.length);
            }
        }
        return {
            win: '\\\\' + host + network.replace(/\//g, '\\'),
            mac: 'smb://' + host + network.split('/').map(encodeURIComponent).join('/')
        };
    }

    return { manager, smb, ugosPath };
})();
