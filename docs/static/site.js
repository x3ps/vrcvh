const labels = document.currentScript.dataset;
for (const code of document.querySelectorAll('pre > code')) {
  const controls = document.createElement('div');
  controls.className = 'copy';
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = labels.copy;
  const status = document.createElement('span');
  status.setAttribute('aria-live', 'polite');
  controls.append(status, button);
  code.parentElement.before(controls);
  button.addEventListener('click', async () => {
    status.textContent = '';
    try {
      await navigator.clipboard.writeText(code.textContent);
      status.textContent = labels.copied;
    } catch {
      status.textContent = labels.manual;
    }
  });
}
