const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const window = {};
vm.runInNewContext(fs.readFileSync(require.resolve('../web/js/paths.js'), 'utf8'), { window });
const { manager, smb } = window.SpacePaths;

test('DSM keeps share and all ancestors of a nested saved scan', () => {
    const roots = {
        platform: 'dsm',
        discovered: [{ path: '/volume1/设计', name: '设计', source: 'dsm:shared' }],
        authorized: [{ path: '/volume1/设计/项目 A', name: '自定义', source: 'saved' }]
    };
    assert.equal(manager('/volume1/设计', roots), '/设计');
    assert.equal(manager('/volume1/设计/项目 A/#1/素材', roots), '/设计/项目 A/#1/素材');
    assert.equal(manager('/volume12/IDeology/AE工程/素材', roots), '/IDeology/AE工程/素材');
    assert.equal(manager('/volume1/设计/文件夹 /文 件.mov', roots), '/设计/文件夹 /文 件.mov');
    assert.equal(manager('/volume1/设计/尾空格 ', roots), '/设计/尾空格 ');
});

test('QNAP uses real shared aliases with path boundaries and the most specific share', () => {
    const roots = { platform: 'qnap', discovered: [
        { path: '/share/CACHEDEV1_DATA/data', name: '团队', source: 'auto:qnap' },
        { path: '/share/CACHEDEV1_DATA/data/p', name: '项目', source: 'auto:qnap' },
        { path: '/share/CACHEDEV1_DATA/data/p/x', name: '保存的子目录', source: 'saved' }
    ] };
    assert.equal(manager('/share/CACHEDEV1_DATA/data/p/x', roots), '/项目/x');
    assert.equal(manager('/share/CACHEDEV1_DATA/data2/片', roots), '/data2/片');
    assert.equal(manager('/share/MD0_DATA/Public/片', roots), '/Public/片');
    assert.equal(manager('/share/Public/片', roots), '/Public/片');
    assert.equal(smb('/share/CACHEDEV1_DATA/data/p/x', roots, 'nas').win, '\\\\nas\\项目\\x');
});

test('fnOS original path and optional SMB address have different roots', () => {
    const path = '/vol2/1000/视频/项目 A/#1%';
    const roots = { platform: 'fnos' };
    assert.equal(manager(path, roots), path);
    assert.equal(smb(path, roots, 'nas').win, '\\\\nas\\视频\\项目 A\\#1%');
    assert.equal(decodeURIComponent(smb(path, roots, 'nas').mac), 'smb://nas/视频/项目 A/#1%');
    assert.equal(manager('/vol02/1000-1-abc/网盘', roots), '/vol02/1000-1-abc/网盘');
});

test('UGOS maps only the outer package mount and keeps user, volume and USB paths', () => {
    const roots = { platform: 'ugos' };
    for (const p of ['/volume2/视频/片', '/home/user/文档', '/usbs/disk1/音乐', '/users/alex/x', '/external/disk']) {
        assert.equal(manager('/var/packages/com.danborad.spacemap/shared' + p, roots), p);
        assert.equal(manager(p, roots), p);
    }
    assert.equal(manager('/shared/volume1/a', roots), '/volume1/a');
    assert.equal(manager('/volume1/共享/shared/volume3/a', roots), '/volume1/共享/shared/volume3/a');
    assert.equal(smb('/var/packages/pkg/shared/volume3/a/b', roots, 'nas').win, '\\\\nas\\a\\b');
});

test('no invented NAS mapping for unrecognized mounts', () => {
    for (const platform of ['docker', 'linux', undefined]) {
        assert.equal(manager('/volume1/路径', { platform }), '/volume1/路径');
        assert.equal(manager('/share/test', { platform }), '/share/test');
    }
    assert.equal(smb('/', {}, 'nas'), null);
});
