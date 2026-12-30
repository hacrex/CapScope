/* Keep direct image links available when JavaScript is disabled. */
(() => {
  const byId = id => document.getElementById(id);
  const tabs = document.querySelectorAll('[data-view]');
  for (const tab of tabs) {
    tab.addEventListener('click', event => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      tabs.forEach(other => other.removeAttribute('aria-current'));
      tab.setAttribute('aria-current', 'true');
      const data = tab.dataset;
      byId('story-title').textContent = data.title;
      byId('story-text').textContent = data.copyText;
      byId('story-link').textContent = data.cta;
      byId('story-link').href = data.link;
      byId('story-zoom').href = tab.href;
      const image = byId('story-image');
      image.width = Number(data.width);
      image.height = Number(data.height);
      image.alt = data.alt;
      image.src = tab.href;
    });
  }

  const dialog = byId('viewer');
  if (typeof dialog.showModal !== 'function') return;
  document.querySelectorAll('[data-zoom]').forEach(link => {
    link.addEventListener('click', event => {
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      byId('full-image').src = link.href;
      byId('full-image').alt = link.querySelector('img').alt;
      dialog.showModal();
    });
  });
  dialog.addEventListener('click', event => {
    if (event.target === dialog) dialog.close();
  });
})();
