// Loaded by DSM's app manager. Keep the application page on the DSM origin.
(function () {
    'use strict';
    SYNO.namespace('SYNO.SDS.App.SpaceMap');
    SYNO.SDS.App.SpaceMap.Instance = Vue.extend({
        render(h) {
            return h('v-app-instance', {
                props: { className: 'SYNO.SDS.App.SpaceMap.Instance' }
            }, [
                h('v-app-window', {
                    ref: 'appWindow',
                    props: {
                        synoId: 'SYNO.SDS.App.SpaceMap.Window',
                        title: 'SpaceMap',
                        width: Math.min(1200, window.innerWidth - 32),
                        height: Math.min(800, window.innerHeight - 80),
                        resizable: true,
                        showHelp: false
                    }
                }, [
                    h('iframe', {
                        attrs: {
                            title: 'SpaceMap',
                            src: '/webman/3rdparty/SpaceMap/index.html'
                        },
                        style: { display: 'block', width: '100%', height: '100%', border: '0' }
                    })
                ])
            ]);
        }
    });
})();
