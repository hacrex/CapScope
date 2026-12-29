"use strict";

// The replay runs entirely on the captured evidence. The slider steps through
// observations, so a long gap never suggests that samples existed in between.
const CapScopeRecorder = (() => {
  function timeline(recording) {
    const s = recording.snapshot;
    const rows = [];
    const add = (ts, type, label, text, data) => {
      if (!Number.isFinite(ts) || ts < recording.from_ms || ts > recording.to_ms) return;
      rows.push({ts, type, label, text, data});
    };
    if (s.deploy && s.deploy.ts <= s.ts) add(s.deploy.ts, 'deploy', 'Deploy', s.deploy.version);
    for (const point of s.metrics || []) add(point.ts, 'metric', 'Sample', '', point);
    for (const line of s.logs || []) add(line.ts, 'log', line.stream === 'combined' ? 'combined' : line.stream === 'e' ? 'stderr' : 'stdout', line.line);
    for (const event of recording.events || []) {
      let label = event.action.replaceAll('_',' ');
      let text = s.container;
      if (event.health) text = event.health;
      if (event.exit_code != null) text = 'Exit ' + event.exit_code;
      if (event.signal != null) text = 'Signal ' + event.signal;
      add(event.ts, 'event', label, text, event);
    }
    // Event time can be more precise than the snapshot timestamp. The API
    // already orders ties by nanoseconds and ID. Stable sort preserves them.
    rows.sort((a,b) => a.ts - b.ts);
    const boundary = rows.find(row => row.ts === s.ts && row.type === 'event' &&
      row.data.action === 'die' && row.data.exit_code === s.exit_code && s.kind !== 'unhealthy');
    if (boundary) {
      boundary.incident = true;
    } else {
      rows.push({ts:s.ts, type:'event', label:'Snapshot', text:s.kind.replaceAll('_',' '), incident:true});
      rows.sort((a,b) => a.ts - b.ts);
    }
    return rows;
  }

  function node(tag, cls, label) {
    const el = document.createElement(tag);
    if (cls) el.className = cls;
    if (label != null) el.textContent = label;
    return el;
  }

  function button(text, action) {
    const item = node('button','rec-btn',text);
    item.type = 'button';
    item.onclick = action;
    return item;
  }

  function assessment(report) {
    const panel = node('section','rec-assessment');
    const head = node('div','rec-line');
    head.append(node('h3','','Crash assessment'), node('span','rec-tag',report.confidence));
    panel.append(head,node('p','rec-conclusion',report.conclusion));
    const facts = node('ul','rec-facts');
    for (const fact of report.evidence) {
      const item = node('li');
      item.append(node('strong','',fact.source),node('span','',fact.detail));
      facts.append(item);
    }
    const checks = node('details','rec-checks');
    checks.append(node('summary','', 'Next checks (' + report.checks.length + ')'));
    for (const check of report.checks) {
      const para = node('p');
      para.append(node('strong','',check.action + '. '), document.createTextNode(check.detail));
      checks.append(para);
    }
    panel.append(facts, checks);
    return panel;
  }

  function offset(ms) {
    if (ms === 0) return 'T 0';
    const seconds = Math.abs(ms) / 1000;
    return (ms < 0 ? '−' : '+') + (seconds < 10 ? seconds.toFixed(3) : seconds.toFixed(1)) + 's';
  }

  function replay(recording, formatTime, memory) {
    const s = recording.snapshot;
    const root = node('section','rec-replay');
    root.setAttribute('aria-label','Incident Time Machine');
    const rows = timeline(recording);
    const header = node('div','rec-line');
    const download = node('a','rec-btn','Download JSON');
    download.href = '/api/snapshots/' + encodeURIComponent(s.id) + '/recorder';
    download.download = 'capscope-recording-' + s.id + '.json';
    header.append(node('h3','','Incident Time Machine'),download);
    root.append(header);
    const notes = [];
    if (!recording.enabled) notes.push('New lifecycle recording is disabled.');
    if (!recording.events.length) notes.push('No lifecycle events in this window. Showing captured snapshot evidence.');
    if (recording.truncated) notes.push('Event limit reached. Some events are omitted.');
    if (notes.length) root.append(node('p','rec-note',notes.join(' ')));

    const filters = node('div','rec-filters');
    filters.setAttribute('role','group');
    filters.setAttribute('aria-label','Filter evidence');
    const readout = node('div','rec-readout');
    const delta = node('strong','rec-delta');
    const wall = node('time','rec-clock');
    const stats = node('span','rec-values');
    readout.append(delta,wall,stats);
    const slider = node('input','rec-slider');
    slider.type = 'range';
    slider.min = '0';
    slider.step = '1';
    slider.setAttribute('aria-label','Evidence position');
    const controls = node('div','rec-controls');
    const count = node('span','rec-count');
    const list = node('div','rec-list');
    list.setAttribute('role','group');
    list.setAttribute('aria-label','Recorded evidence');
    let shown = [], index = 0, timer = null;
    let items = [];
    const play = button('Play', togglePlay);
    const prev = button('Previous', () => seek(index-1));
    const next = button('Next', () => seek(index+1));
    const jump = button('Jump to incident', () => seek(shown.findIndex(row => row.incident)));
    controls.append(play,prev,next,jump,count);
    root.append(filters,readout,slider,controls,list);

    function describe(point) {
      return 'CPU ' + point.cpu.toFixed(1) + '% · ' + memory(point.mem) +
        (point.mem_limit > 0 ? ' / ' + memory(point.mem_limit) : '');
    }

    function pause() {
      clearInterval(timer);
      timer = null;
      play.textContent = 'Play';
    }

    function select(i) {
      if (items[index]) items[index].removeAttribute('aria-current');
      index = Math.min(shown.length-1,Math.max(i,0));
      const row = shown[index], item = items[index];
      item.setAttribute('aria-current','step');
      slider.value = String(index);
      delta.textContent = offset(row.ts-s.ts);
      wall.textContent = formatTime(row.ts);
      wall.dateTime = new Date(row.ts).toISOString();
      count.textContent = (index+1) + ' / ' + shown.length;
      slider.setAttribute('aria-valuetext', count.textContent + ', ' + wall.textContent + ', ' + row.label);
      const last = rows.findLast(r => r.type === 'metric' && r.ts <= row.ts);
      stats.textContent = last ? describe(last.data) + (last.ts === row.ts ? '' : ' · sampled ' + formatTime(last.ts)) : 'No earlier sample';
      prev.disabled = index === 0;
      next.disabled = index === shown.length-1;
      play.disabled = shown.length < 2;
      if (next.disabled) pause();
      const top = item.offsetTop;
      if (top < list.scrollTop || top + item.offsetHeight > list.scrollTop + list.clientHeight) {
        list.scrollTop = Math.max(0, top - list.clientHeight / 2);
      }
    }

    function seek(i) {
      pause();
      select(i);
    }

    function togglePlay() {
      if (timer !== null) return pause();
      if (index === shown.length-1) select(0);
      play.textContent = 'Pause';
      timer = setInterval(() => {
        if (!root.isConnected || root.getClientRects().length === 0 || document.hidden) return pause();
        select(index+1);
      }, 850);
    }

    function show(type) {
      pause();
      for (const filter of filters.children) {
        filter.setAttribute('aria-pressed',String(filter.dataset.type === type));
      }
      // Keep the incident visible under every filter as a point of reference.
      shown = rows.filter(r => type === 'all' || r.type === type || r.incident);
      items = shown.map((row, i) => {
        const item = button('', () => seek(i));
        item.className = 'rec-row rec-' + row.type + (row.incident ? ' rec-boundary' : '');
        item.append(node('span','rec-when', offset(row.ts-s.ts)),
                    node('span','rec-kind',row.incident ? 'Incident' : row.label),
                    node('span','rec-text',row.type === 'metric' ? describe(row.data) : row.text));
        item.title = formatTime(row.ts);
        return item;
      });
      list.replaceChildren(...items);
      const incident = shown.findIndex(r => r.incident);
      select(incident);
    }

    for (const [key,label] of [['all','All'],['event','Lifecycle'],['log','Logs'],['metric','Resources'],['deploy','Deploys']]) {
      const filter = button(label,() => show(key));
      filter.dataset.type = key;
      filter.disabled = key !== 'all' && !rows.some(row => row.type === key && !row.incident);
      filters.append(filter);
    }
    slider.oninput = () => seek(Number(slider.value));
    show('all');
    // The card is initially detached. Scroll within the list once it has dimensions.
    requestAnimationFrame(() => { if (root.isConnected) select(index); });
    return root;
  }

  return {timeline,assessment,replay};
})();
