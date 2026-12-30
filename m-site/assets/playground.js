'use strict';

// Relative seconds from cmd/seed-demo. Keep sample gaps visible.
const incidents = {
  shop: {
    image: 'shop:1.4',
    samples: Array.from({length:25}, (_,i) => ({t:(i-25)*10, mib:202+i*12, cpu:20+i})),
    events: [[-270,'Deploy v1.4'],[-260,'Container started'],[-30,'Health check failed'],
      [-26,'WARN cache eviction queue full'],[-2,'ERROR allocation failed'],[-1,'Runtime recorded OOM']],
    finding: 'Out of memory confirmed',
    why: 'The runtime recorded an OOM event one second before exit. Memory rose from 202 to 490 MiB. Check cache growth and compare v1.4 with the previous release.'
  },
  blog: {
    image: 'blog:2.1',
    samples: [{t:-10,mib:90,cpu:5}],
    events: [[-180,'Container started'],[-3,'INFO request completed'],[-0.1,'Kill event · signal 9']],
    finding: 'SIGKILL recorded',
    why: 'Signal 9 arrived 100 ms before exit. The sender is unknown. A single memory sample and exit 137 cannot establish OOM. Check runtime and deployment audit logs.'
  }
};
const el = id => document.getElementById(id);
const stamp = t => (t > 0 ? '+' : '') + t + 's';
let incident, steps, index, timer, url;

function pause() {
  clearInterval(timer);
  timer = null;
}

function render(i) {
  index = i;
  const t = steps[i], last = i === steps.length-1;
  if (last) pause();
  const samples = incident.samples.filter(s => s.t <= t);
  const sample = samples.at(-1);
  const x = time => 8 + 584*(time-steps[0])/(5-steps[0]);
  const y = mib => 160-150*mib/512;
  el('trace').setAttribute('points', samples.map(s => [x(s.t),y(s.mib)].join(',')).join(' '));
  el('point').style.display = sample ? '' : 'none';
  if (sample) {
    el('point').setAttribute('cx',x(sample.t));
    el('point').setAttribute('cy',y(sample.mib));
  }
  el('cursor').setAttribute('d','M'+x(t)+' 0V165');
  el('clock').textContent = 'T'+stamp(t);
  el('memory').textContent = (sample ? sample.mib : '—')+' / 512 MiB';
  el('cpu').textContent = sample ? 'CPU '+sample.cpu+'% at '+stamp(sample.t) : 'Awaiting first sample';
  el('seek').value = i;
  el('seek').setAttribute('aria-valuetext',stamp(t)+' relative to exit');
  el('count').textContent = (i+1)+' / '+steps.length;
  el('prev').disabled = !i;
  el('next').disabled = el('end').disabled = last;
  el('play').textContent = timer ? 'Pause' : last ? 'Replay' : 'Play';
  const current = incident.events.findLastIndex(([at]) => at <= t);
  Array.from(el('events').children).forEach((b,j) => {
    b.setAttribute('aria-current',String(current === j));
    b.dataset.future = j > current;
  });
  const resolved = t >= incident.events.at(-3)[0];
  el('finding').textContent = resolved ? incident.finding : incident.events[current][1];
  el('why').textContent = resolved ? incident.why : 'No cause confirmed yet. Look for a runtime event just before exit.';
}
function jump(i) {
  pause();
  render(i);
}
function select(name) {
  incident = incidents[name];
  document.querySelectorAll('[data-case]').forEach(b => b.setAttribute('aria-pressed',String(b.dataset.case === name)));
  el('image').textContent = incident.image;
  steps = [...new Set([...incident.events.map(e => e[0]), ...incident.samples.map(s => s.t)])].sort((a,b) => a-b);
  el('seek').max = steps.length-1;
  el('events').replaceChildren(...incident.events.map(([t,label]) => {
    const b = document.createElement('button'), time = document.createElement('time');
    time.textContent = stamp(t);
    b.append(time,label);
    b.onclick = () => jump(steps.indexOf(t));
    return b;
  }));
  if (url) URL.revokeObjectURL(url);
  const data = {synthetic:true, timeUnit:'seconds relative to exit',limitMiB:512,...incident};
  url = URL.createObjectURL(new Blob([JSON.stringify(data,null,2)], {type:'application/json'}));
  el('save').href = url;
  el('save').download = 'capscope-'+name+'-sample.json';
  jump(steps.length-1);
}
for (const item of Object.values(incidents)) item.events.push([0,'Exit 137'],[5,'Container removed']);
document.querySelectorAll('[data-case]').forEach(b => b.onclick = () => select(b.dataset.case));
el('prev').onclick = () => jump(index-1);
el('next').onclick = () => jump(index+1);
el('end').onclick = () => jump(steps.length-1);
el('seek').oninput = e => jump(Number(e.target.value));
el('play').onclick = () => {
  if (timer) return jump(index);
  timer = setInterval(() => render(index+1), 480);
  render(index === steps.length-1 ? 0 : index);
};
select('shop');
