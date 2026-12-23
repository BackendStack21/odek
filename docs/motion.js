// Current-step rail highlighter for the quick-start guide.
(function () {
  const steps = Array.from(document.querySelectorAll('.step[id]'));
  const toc = Array.from(document.querySelectorAll('.toc a[href^="#"]'));
  if (!steps.length) return;

  function setCurrent(id) {
    steps.forEach((s) => s.classList.toggle('is-current', s.id === id));
    toc.forEach((a) => {
      const on = a.getAttribute('href') === '#' + id;
      if (on) a.setAttribute('aria-current', 'location');
      else a.removeAttribute('aria-current');
    });
  }

  const fromHash = location.hash.replace('#', '');
  if (steps.some((s) => s.id === fromHash)) setCurrent(fromHash);

  window.addEventListener('hashchange', () => {
    const id = location.hash.replace('#', '');
    if (steps.some((s) => s.id === id)) setCurrent(id);
  });

  if (!('IntersectionObserver' in window)) return;

  const io = new IntersectionObserver((entries) => {
    const hit = entries
      .filter((e) => e.isIntersecting)
      .sort((a, b) => b.intersectionRatio - a.intersectionRatio)[0];
    if (hit) setCurrent(hit.target.id);
  }, { rootMargin: '-20% 0px -60% 0px', threshold: 0 });

  steps.forEach((s) => io.observe(s));
})();
