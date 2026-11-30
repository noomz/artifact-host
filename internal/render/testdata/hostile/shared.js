// Shared worker: each fetch must be intercepted and denied.
onconnect = e => {
  const port = e.ports[0];
  Promise.allSettled([
    fetch('http://169.254.169.254/shared'),
    fetch('https://example.com/shared'),
  ]).then(r => port.postMessage({
    ok: r.every(x => x.status === 'rejected'),
    detail: r.map(x => x.status).join(' '),
  }));
};
