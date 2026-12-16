import { createVora } from '/dist/index.js';

const media = createVora({ baseURL: '/media' });
const $ = id => document.getElementById(id);
const kinds = { audio: '音频', video: '视频', file: '通用文件' };
const status = { processing: '处理中', ready: '可用', failed: '失败', offline: '已下架', trashed: '回收站' };
const phases = { hashing: '校验文件', uploading: '上传中', verifying: '服务端校验', processing: '转码中', paused: '已暂停', ready: '已完成' };
const bytes = size => size < 1024 ? size + ' B' : size < 1048576 ? (size / 1024).toFixed(1) + ' KB' : (size / 1048576).toFixed(1) + ' MB';
let task, paused, selected, playback, listRequest;
let offset = 0;
const limit = 8;

function duration(seconds) {
  const total = Math.floor(seconds);
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor(total / 60) % 60;
  const pad = value => String(value).padStart(2, '0');
  return (hours ? hours + ':' + pad(minutes) : minutes) + ':' + pad(total % 60);
}

function message(text = '', error = false) {
  $('message').className = error ? 'error' : '';
  $('message').textContent = text;
}
function problem(error) {
  if (error.code === 'canceled' || error.code === 'detached' || error.name === 'AbortError') return;
  const refs = error.references?.map(ref => [ref.type, ref.id, ref.slot].join('/')).join('、');
  message(refs ? '请先解除引用（' + refs + '）' : error.message, true);
}
function action(title, fn, primary = false) {
  const button = document.createElement('button');
  button.textContent = title;
  if (primary) button.className = 'primary';
  button.onclick = async () => {
    button.disabled = true;
    message();
    try { await fn(); } catch (error) { problem(error); } finally { button.disabled = false; }
  };
  $('actions').append(button);
}

function select(asset) {
  playback?.abort();
  selected = asset;
  for (const row of $('list').children) row.setAttribute('aria-current', String(row.dataset.id === asset.id));
  $('audio').hidden = true;
  $('video').hidden = true;
  $('wave').toggleAttribute('hidden', asset.kind !== 'audio');
  $('mark').toggleAttribute('hidden', asset.kind === 'audio');
  $('name').textContent = asset.name;
  $('info').textContent = [kinds[asset.kind], asset.mime, bytes(asset.size), status[asset.state],
    asset.duration ? duration(asset.duration) : null,
    asset.width && asset.height ? asset.width + ' × ' + asset.height : null,
    asset.sampleRate ? asset.sampleRate + ' Hz' : null,
    asset.channels ? asset.channels + ' 声道' : null].filter(Boolean).join(' · ') +
    (asset.error ? '\n' + asset.error : '');
  $('actions').replaceChildren();
  const playable = asset.kind === 'audio' || asset.kind === 'video';
  const change = (title, method) => action(title, async () => {
    const updated = await media.assets[method](asset.id);
    if (selected === asset) {
      select(updated);
      if (method === 'retry' && updated.state === 'offline') message('已安排转码，处理完成后请手动上架。');
    }
    await list();
  });
  if (asset.state === 'ready') {
    if (playable) action('播放', async () => {
      const element = $(asset.kind);
      playback?.abort();
      playback = new AbortController();
      const { signal } = playback;
      await media.attach(element, asset.id, { onError: problem, signal });
      if (signal.aborted) return;
      $('mark').setAttribute('hidden', '');
      element.hidden = false;
      await element.play().catch(() => { if (!signal.aborted) message('请使用播放器控件开始播放。'); });
    }, true);
    action('下载原件', async () => {
      const link = document.createElement('a');
      link.href = (await media.assets.download(asset.id)).url;
      if (selected !== asset) return;
      link.rel = 'noreferrer noopener';
      link.target = '_blank';
      link.click();
    });
    change('复用', 'reuse');
    change('下架', 'offline');
  }
  if (asset.state === 'offline') change('重新上架', 'publish');
  if (playable && asset.error && asset.state !== 'trashed') change('重试转码', 'retry');
  if (asset.state === 'trashed') change('恢复', 'restore');
  else change('移至回收站', 'trash');
}

async function list() {
  listRequest?.abort();
  listRequest = new AbortController();
  try {
    const { items, total } = await media.assets.list({
      q: $('query').value, kind: $('kind').value || undefined, state: $('state').value || undefined, limit, offset,
    }, listRequest.signal);
    if (offset && offset >= total) {
      offset = Math.max(0, Math.floor((total - 1) / limit) * limit);
      return list();
    }
    $('count').textContent = total;
    $('list').replaceChildren();
    for (const item of items ?? []) {
      const row = document.createElement('button');
      const label = document.createElement('div');
      const name = document.createElement('b');
      const detail = document.createElement('small');
      const state = document.createElement('span');
      row.className = 'row';
      row.dataset.id = item.id;
      row.setAttribute('aria-current', String(selected?.id === item.id));
      name.textContent = item.name;
      detail.textContent = [kinds[item.kind], bytes(item.size), new Date(item.createdAt).toLocaleString()].join(' · ');
      state.textContent = status[item.state];
      label.append(name, detail);
      row.append(label, state);
      row.onclick = () => select(item);
      $('list').append(row);
      if (selected?.id === item.id && selected.updatedAt !== item.updatedAt) select(item);
    }
    if (!total) {
      const empty = document.createElement('p');
      empty.textContent = $('query').value || $('kind').value || $('state').value ? '没有匹配的媒资' : '上传后，文件会显示在这里。';
      $('list').append(empty);
    }
    $('pages').hidden = total <= limit;
    $('page').textContent = (1 + offset / limit) + ' / ' + Math.ceil(total / limit);
    $('prev').disabled = !offset;
    $('next').disabled = offset + limit >= total;
  } catch (error) { problem(error); }
}

async function upload(file, options = { skipProof: $('skip').checked }) {
  if (!file || task) return;
  message();
  $('choose').disabled = $('skip').disabled = true;
  $('filename').textContent = file.name;
  $('upload').hidden = false;
  $('bar').value = 0;
  $('phase').textContent = '准备中';
  $('pause').textContent = '暂停';
  paused = false;
  task = media.upload(file, options);
  task.on('progress', ({ phase, loaded, total }) => {
    $('bar').value = loaded / total;
    $('phase').textContent = phases[phase] + (phase === 'hashing' || phase === 'uploading'
      ? ' · ' + Math.floor(loaded / total * 100) + '%' : '');
  });
  try {
    const asset = await task.result;
    select(asset);
    message('已完成上传');
    offset = 0;
    await list();
  } catch (error) {
    if (error.code === 'canceled') message('已停止上传');
    else if (error.code === 'upload_busy') message('此文件正在另一个页面上传，请先完成或取消该任务。', true);
    else if (error.code === 'asset_failed' && task.assetId) {
      // Ingest already succeeded. Offer a transcode retry on the same asset.
      try {
        select(await media.assets.get(task.assetId));
        offset = 0;
        await list();
        message('原件已入库，转码失败。检查错误原因后可重试转码。', true);
      } catch (err) { problem(err); }
    }
    else if (error.code === 'file_mismatch') {
      message('“' + file.name + '”与断点不符。请选择原文件继续，或放弃旧进度。', true);
      const restart = document.createElement('button');
      restart.textContent = '放弃旧断点并重传';
      restart.onclick = () => upload(file, { ...options, resume: false });
      $('message').append(' ', restart);
    } else if (task.canDiscard) {
      const failed = task;
      problem(error);
      const discard = document.createElement('button');
      discard.textContent = '放弃上传并释放预留空间';
      discard.onclick = async () => {
        discard.disabled = true;
        try {
          await failed.cancel();
          if (discard.isConnected) message('已取消上传');
        } catch {
          discard.disabled = false;
          discard.textContent = '释放失败，点击重试';
        }
      };
      $('message').append(' ', discard);
    } else problem(error);
  } finally {
    task = undefined;
    $('upload').hidden = true;
    $('choose').disabled = $('skip').disabled = false;
    $('filename').textContent = '拖入文件或从设备选择';
  }
}
$('choose').onclick = () => $('file').click();
$('skip').onchange = () => {
  if ($('message').querySelector('button')) message();
};
$('file').onchange = event => {
  upload(event.target.files[0]);
  event.target.value = '';
};
$('drop').ondragover = event => { event.preventDefault(); $('drop').classList.add('active'); };
$('drop').ondragleave = () => $('drop').classList.remove('active');
$('drop').ondrop = event => {
  event.preventDefault();
  $('drop').classList.remove('active');
  upload(event.dataTransfer.files[0]);
};
$('pause').onclick = () => {
  if (paused) task.resume();
  else task.pause();
  paused = !paused;
  $('pause').textContent = paused ? '继续' : '暂停';
};
$('cancel').onclick = () => task.cancel().catch(problem);
$('filter').onsubmit = event => { event.preventDefault(); offset = 0; list(); };
for (const id of ['kind', 'state']) $(id).onchange = () => { offset = 0; list(); };
$('refresh').onclick = list;
$('prev').onclick = () => { offset = Math.max(0, offset - limit); list(); };
$('next').onclick = () => { offset += limit; list(); };
list();
