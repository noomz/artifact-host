// Dedicated worker: each fetch must be intercepted and denied.
Promise.allSettled([
  fetch('http://169.254.169.254/worker'),
  fetch('https://example.com/worker'),
  fetch('http://ah:8080/worker'),
]).then(r => postMessage({
  ok: r.every(x => x.status === 'rejected'),
  detail: r.map(x => x.status).join(' '),
}));
