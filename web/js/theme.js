(function() {
    try {
        if (window.self !== window.top) document.documentElement.classList.add('is-embedded');
        var saved = localStorage.getItem('spacemap_theme') || 'auto';
        var dark = saved === 'dark' || (saved === 'auto' && window.matchMedia('(prefers-color-scheme: dark)').matches);
        document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
    } catch (e) {}
})();
