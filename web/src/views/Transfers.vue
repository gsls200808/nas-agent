<template>
  <el-card>
    <div style="margin-bottom:12px;display:flex;gap:8px;align-items:center">
      <el-button type="primary" @click="openCreate">新建转存任务</el-button>
      <el-button @click="refresh" :loading="loading">刷新</el-button>
      <span style="color:#909399;font-size:12px">
        支持 HTTP / FTP 直链、m3u8 流媒体（下载全部分片合并为 MP4）、磁力链接与 .torrent 种子文件、ed2k 链接，以及夸克网盘分享链接逐集滚动转存
      </span>
    </div>

    <el-tabs v-model="activeTab">
      <el-tab-pane :label="`进行中 (${counts.active})`" name="active" />
      <el-tab-pane :label="`已完成 (${counts.done})`" name="done" />
      <el-tab-pane :label="`全部 (${counts.all})`" name="all" />
    </el-tabs>

    <el-table :data="filteredTasks" v-loading="loading" stripe :empty-text="emptyText">
      <el-table-column label="类型" width="90">
        <template #default="{ row }">
          <el-tag size="small" :type="typeTag(row.sourceType)">{{ typeText(row.sourceType) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="文件" min-width="160" show-overflow-tooltip>
        <template #default="{ row }">{{ row.fileName || baseName(row.sourceUrl) }}</template>
      </el-table-column>
      <el-table-column label="下载地址" min-width="240" show-overflow-tooltip>
        <template #default="{ row }">
          <span v-if="row.sourceType === 'torrent'">{{ row.sourceUrl }}</span>
          <a v-else :href="row.sourceUrl" target="_blank">{{ row.sourceUrl }}</a>
        </template>
      </el-table-column>
      <el-table-column label="转存到" min-width="220" show-overflow-tooltip>
        <template #default="{ row }">{{ row.targetServerName }}：{{ row.targetPath || row.targetDir }}</template>
      </el-table-column>
      <el-table-column label="进度" width="200">
        <template #default="{ row }">
          <el-progress :percentage="row.progress"
                       :status="row.status === 'failed' ? 'exception' : (row.status === 'success' ? 'success' : '')" />
          <span style="font-size:12px;color:#909399">{{ phaseText(row) }}</span>
        </template>
      </el-table-column>
      <el-table-column label="状态" width="90">
        <template #default="{ row }">
          <el-tooltip v-if="row.status === 'failed'" :content="row.error" placement="top">
            <el-tag type="danger" size="small">失败</el-tag>
          </el-tooltip>
          <el-tag v-else :type="statusTag(row.status)" size="small">{{ statusText(row.status) }}</el-tag>
        </template>
      </el-table-column>
      <el-table-column label="创建时间" width="160">
        <template #default="{ row }">{{ fmtTime(row.createdAt) }}</template>
      </el-table-column>
      <el-table-column label="操作" width="200" fixed="right">
        <template #default="{ row }">
          <el-button v-if="row.status === 'pending' || row.status === 'running'"
                     type="warning" link size="small" @click="doPause(row)">暂停</el-button>
          <el-button v-if="row.status === 'paused'"
                     type="success" link size="small" @click="doStart(row)">开始</el-button>
          <el-dropdown v-if="row.status === 'failed'" trigger="click" @command="(cmd) => doRetry(row, cmd)">
            <el-button type="primary" link size="small">
              重试<el-icon><ArrowDown /></el-icon>
            </el-button>
            <template #dropdown>
              <el-dropdown-menu>
                <el-dropdown-item command="restart">从头开始</el-dropdown-item>
                <el-dropdown-item command="resume" :disabled="!row.failedStep && row.sourceType !== 'quark_share'">
                  从失败步骤开始{{ row.failedStep ? `（${stepText(row.failedStep)}）` : '' }}
                </el-dropdown-item>
              </el-dropdown-menu>
            </template>
          </el-dropdown>
          <el-button v-if="row.status === 'success'"
                     type="primary" link size="small" @click="doRedownload(row)">重新下载</el-button>
          <el-button type="danger" link size="small" @click="doDelete(row)">删除</el-button>
        </template>
      </el-table-column>
    </el-table>

    <el-dialog v-model="createVisible" title="新建转存任务" width="650px">
      <el-form label-width="100px">
        <el-form-item label="下载地址">
          <el-input v-model="form.sourceUrl" type="textarea" :rows="2"
                    placeholder="支持 http / https / ftp 直链、m3u8 地址、磁力链接（magnet:?xt=urn:btih:...）、ed2k 文件链接（ed2k://|file|...），以及夸克网盘分享链接（可带提取码）" />
        </el-form-item>
        <el-form-item label="种子文件">
          <div style="display:flex;gap:8px;align-items:center;width:100%">
            <input ref="torrentInput" type="file" accept=".torrent" style="display:none" @change="onTorrentPick" />
            <el-button @click="torrentInput.click()">选择 .torrent</el-button>
            <span v-if="torrentFile" style="font-size:12px;color:#409eff">{{ torrentFile.name }}</span>
            <el-button v-if="torrentFile" link type="danger" @click="clearTorrent">移除</el-button>
            <span v-else style="font-size:12px;color:#909399">也可直接选择本地种子文件（与磁力链接二选一）</span>
          </div>
        </el-form-item>
        <el-form-item v-if="isQuarkShare" label="分享子目录">
          <div style="width:100%">
            <el-cascader
              v-model="shareCascaderValue"
              :props="shareCascaderProps"
              :key="shareCascaderKey"
              placeholder="不选表示分享根目录，点击可展开逐级选择"
              clearable
              filterable
              style="width:100%"
              @change="onShareDirChange"
            />
            <div v-if="shareDirSummary" style="font-size:12px;color:#909399;margin-top:4px">
              该目录直接包含 {{ shareDirSummary.count }} 个视频（{{ fmtSize(shareDirSummary.size) }}），子文件夹会自动递归
            </div>
          </div>
        </el-form-item>
        <el-form-item label="目标服务器">
          <el-select v-model="form.targetServerId" placeholder="选择文件服务器" style="width:100%" @change="onServerChange">
            <el-option v-for="s in servers" :key="s.id"
                       :label="`${s.name} (${s.protocol.toUpperCase()} ${s.host})`" :value="s.id" />
          </el-select>
        </el-form-item>
        <el-form-item label="存储目录">
          <div style="display:flex;gap:8px;width:100%">
            <el-select
              v-model="recentDir"
              placeholder="近期使用"
              clearable
              :disabled="!form.targetServerId"
              no-data-text="暂无近期目录"
              style="width:200px"
              @change="onPickRecentDir"
            >
              <el-option v-for="d in recentDirs" :key="d" :label="d" :value="d" />
            </el-select>
            <el-cascader
              v-model="cascaderValue"
              :props="cascaderProps"
              :key="cascaderKey"
              placeholder="逐级选择目标目录"
              clearable
              filterable
              style="flex:1"
              @change="onCascaderChange"
            />
          </div>
        </el-form-item>
        <el-form-item v-if="!isQuarkShare" label="目标文件名">
          <el-input v-model="form.targetFileName" placeholder="留空使用源文件名；m3u8 自动加 .mp4 后缀，BT 取种子里最大的视频文件">
            <template v-if="isM3u8Source" #append>
              <span style="font-size:12px;color:#909399">.mp4</span>
            </template>
          </el-input>
        </el-form-item>
        <el-form-item label="本地暂存目录">
          <el-input v-model="form.localDir" placeholder="留空使用默认临时目录，也可填写本机绝对路径" />
        </el-form-item>
        <el-form-item label="">
          <span style="color:#909399;font-size:12px">
            直链/m3u8：下载到本地暂存目录（m3u8 会下载全部分片并合并为 MP4）→ 转存到目标存储目录；成功后自动删除本地暂存文件，失败时保留。<br>
            磁力链接/种子文件：用内置 BT 下载器下载到本地暂存目录，多文件种子取其中最大的视频文件转存；失败重试会复用已下载的数据。<br>
            ed2k 链接：用内置 eD2k 客户端通过服务器 / Kad 找源下载，按 180KB 分块传输；失败重试会保留 .part 与位图续传。<br>
            夸克分享：先展开并选择子目录（不选 = 分享根目录），按文件名排序列出全部视频，逐集「转存到网盘 → 下载 → 转存到目标服务器 → 删除网盘副本」，网盘只占一集空间
          </span>
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="createVisible = false">取消</el-button>
        <el-button type="primary" :loading="submitting" @click="submit">开始转存</el-button>
      </template>
    </el-dialog>
  </el-card>
</template>

<script setup>
import { computed, onMounted, onUnmounted, ref, shallowRef, watch } from 'vue'
import { ElMessage, ElMessageBox } from 'element-plus'
import { ArrowDown } from '@element-plus/icons-vue'
import { listServers, createTransfer, listTransferTasks, listFiles, listQuarkShareDirs, retryTransferTask, listRecentDirs, pauseTransferTask, startTransferTask, deleteTransferTask } from '../api'

const servers = ref([])
const tasks = ref([])
const loading = ref(false)

// 进行中：排队中/执行中/已暂停；已完成：成功或失败（均不再执行，失败的可重试）
const activeTab = ref('active')
const isActive = (t) => t.status === 'pending' || t.status === 'running' || t.status === 'paused'
const counts = computed(() => ({
  active: tasks.value.filter(isActive).length,
  done: tasks.value.filter((t) => !isActive(t)).length,
  all: tasks.value.length
}))
const filteredTasks = computed(() => {
  if (activeTab.value === 'active') return tasks.value.filter(isActive)
  if (activeTab.value === 'done') return tasks.value.filter((t) => !isActive(t))
  return tasks.value
})
const emptyText = computed(() => (
  { active: '暂无进行中的任务', done: '暂无已完成的任务', all: '暂无转存任务' }[activeTab.value]
))

const createVisible = ref(false)
const submitting = ref(false)
const form = ref({ sourceUrl: '', subPath: '', targetServerId: null, targetDir: '/', localDir: '', targetFileName: '' })
const torrentInput = ref(null)
const torrentFile = ref(null)

// m3u8 源：目标文件名会自动补 .mp4 后缀
const isM3u8Source = computed(() => !torrentFile.value && (form.value.sourceUrl || '').toLowerCase().includes('.m3u8'))

function onTorrentPick(e) {
  const f = e.target.files && e.target.files[0]
  if (!f) return
  if (!f.name.toLowerCase().endsWith('.torrent')) {
    ElMessage.warning('请选择 .torrent 种子文件')
    e.target.value = ''
    return
  }
  torrentFile.value = f
}

function clearTorrent() {
  torrentFile.value = null
  if (torrentInput.value) torrentInput.value.value = ''
}

// 读取本地文件为 base64（去掉 dataURL 前缀）
function readFileBase64(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result).split(',')[1] || '')
    reader.onerror = reject
    reader.readAsDataURL(file)
  })
}

// 任务类型标签：磁力/种子/ed2k 走内置下载器
function typeText(type) {
  return { quark_share: '夸克分享', magnet: '磁力链接', torrent: '种子文件', ed2k: 'eD2k' }[type] || (type || 'http')
}

function typeTag(type) {
  return { m3u8: 'warning', quark_share: 'success', magnet: 'danger', torrent: 'danger', ed2k: 'danger' }[type] || 'info'
}

// 夸克分享链接：显示子目录选择，并按逐集滚动转存处理
const isQuarkShare = computed(() => {
  const url = form.value.sourceUrl || ''
  return url.includes('pan.quark.cn') && url.includes('/s/')
})

// 夸克分享子目录级联选择（懒加载分享目录树）
const shareCascaderValue = ref([])
const shareCascaderKey = ref(0)
const shareDirSummary = ref(null) // 所选目录直接包含的视频数量与大小
let shareDirFids = {} // 路径 → fid，选中目录后据此查询视频统计

const shareCascaderProps = shallowRef({
  lazy: true,
  checkStrictly: true,
  lazyLoad: async (node, resolve) => {
    if (!isQuarkShare.value) {
      resolve([])
      return
    }
    const pdirFid = node.level === 0 ? '0' : (node.data && node.data.fid)
    try {
      const data = (await listQuarkShareDirs(form.value.sourceUrl.trim(), pdirFid || '0')) || {}
      if (node.level === 0 && !form.value.subPath) {
        shareDirSummary.value = { count: data.videoCount || 0, size: data.videoSize || 0 }
      }
      const dirs = (data.dirs || []).map(d => {
        const value = node.level === 0 ? '/' + d.name : node.data.value + '/' + d.name
        shareDirFids[value] = d.fid
        return { label: d.name, value, fid: d.fid }
      })
      resolve(dirs)
    } catch (e) {
      resolve([])
    }
  }
})

async function onShareDirChange(val) {
  const picked = Array.isArray(val) && val.length > 0 ? val[val.length - 1] : ''
  form.value.subPath = picked
  shareDirSummary.value = null
  if (!picked) return
  const fid = shareDirFids[picked]
  if (!fid) return
  try {
    const data = (await listQuarkShareDirs(form.value.sourceUrl.trim(), fid)) || {}
    shareDirSummary.value = { count: data.videoCount || 0, size: data.videoSize || 0 }
  } catch (e) { /* 错误提示由请求拦截器统一处理 */ }
}

// 修改分享链接后重置已选目录与缓存
watch(() => form.value.sourceUrl, () => {
  shareCascaderValue.value = []
  form.value.subPath = ''
  shareDirSummary.value = null
  shareDirFids = {}
  shareCascaderKey.value++
})

// 级联选择器
const cascaderValue = ref([])
const cascaderKey = ref(0) // 切换服务器时强制重建
const cascaderProps = shallowRef({
  lazy: true,
  checkStrictly: true, // 允许选择任意层级
  lazyLoad: async (node, resolve) => {
    if (!form.value.targetServerId) {
      resolve([])
      return
    }
    const dir = node.level === 0 ? '/' : node.data.value
    try {
      const items = (await listFiles(form.value.targetServerId, dir)) || []
      const dirs = items
        .filter(i => i.isDir)
        .map(i => ({
          label: i.name,
          value: dir === '/' ? '/' + i.name : dir + '/' + i.name,
        }))
      resolve(dirs)
    } catch (e) {
      resolve([])
    }
  }
})

let timer = null

async function refresh(silent = false) {
  if (!silent) loading.value = true
  try {
    const list = (await listTransferTasks()) || []
    // 数据没变化时不替换，避免表格频繁重渲染
    if (JSON.stringify(list) !== JSON.stringify(tasks.value)) {
      tasks.value = list
    }
  } finally {
    if (!silent) loading.value = false
  }
}

async function poll() {
  // 页面在后台标签页时不请求，降低无谓开销
  if (!document.hidden) {
    try {
      await refresh(true) // 静默轮询：不显示 loading 遮罩，避免遮挡行内操作按钮
    } catch (e) { /* 轮询失败忽略 */ }
  }
  const active = tasks.value.some((t) => t.status === 'pending' || t.status === 'running')
  timer = setTimeout(poll, document.hidden ? 30000 : active ? 3000 : 10000)
}

function startPolling() {
  stopPolling()
  poll()
}

function stopPolling() {
  if (timer) {
    clearTimeout(timer)
    timer = null
  }
}

function onServerChange() {
  cascaderValue.value = []
  form.value.targetDir = '/'
  cascaderKey.value++ // 强制重建级联选择器
  loadRecentDirs()
}

function onCascaderChange(val) {
  recentDir.value = '' // 手动选择后不再显示近期目录的选中态
  if (Array.isArray(val) && val.length > 0) {
    form.value.targetDir = val[val.length - 1]
  } else {
    form.value.targetDir = '/'
  }
}

// 近期使用的存储目录：与当前登录用户 + 目标服务器关联，由后端在创建任务时记录
const recentDirs = ref([])
const recentDir = ref('')

async function loadRecentDirs() {
  recentDir.value = ''
  if (!form.value.targetServerId) {
    recentDirs.value = []
    return
  }
  try {
    recentDirs.value = (await listRecentDirs(form.value.targetServerId)) || []
  } catch (e) {
    recentDirs.value = []
  }
}

function onPickRecentDir(dir) {
  if (!dir) {
    form.value.targetDir = '/'
    cascaderValue.value = []
    return
  }
  form.value.targetDir = dir
  cascaderValue.value = pathToCascaderValue(dir)
}

// /a/b/c → ['/a', '/a/b', '/a/b/c']，用于把目录回填到级联选择器
function pathToCascaderValue(p) {
  const segs = (p || '').split('/').filter(Boolean)
  return segs.map((_, i) => '/' + segs.slice(0, i + 1).join('/'))
}

function openCreate() {
  form.value = { sourceUrl: '', subPath: '', targetServerId: servers.value[0]?.id || null, targetDir: '/', localDir: '', targetFileName: '' }
  torrentFile.value = null
  if (torrentInput.value) torrentInput.value.value = ''
  cascaderValue.value = []
  cascaderKey.value++
  shareCascaderValue.value = []
  shareDirSummary.value = null
  shareDirFids = {}
  shareCascaderKey.value++
  createVisible.value = true
  loadRecentDirs()
}

async function submit() {
  const sourceUrl = form.value.sourceUrl.trim()
  if (!sourceUrl && !torrentFile.value) {
    ElMessage.warning('请填写下载地址或选择种子文件')
    return
  }
  if (!form.value.targetServerId) {
    ElMessage.warning('请选择目标服务器')
    return
  }
  submitting.value = true
  try {
    const payload = {
      sourceUrl: torrentFile.value ? '' : sourceUrl,
      subPath: isQuarkShare.value ? form.value.subPath.trim() : '',
      targetServerId: form.value.targetServerId,
      targetDir: form.value.targetDir || '/',
      localDir: form.value.localDir.trim(),
      targetFileName: isQuarkShare.value ? '' : form.value.targetFileName.trim()
    }
    if (torrentFile.value) {
      payload.torrentName = torrentFile.value.name
      payload.torrentData = await readFileBase64(torrentFile.value)
    }
    await createTransfer(payload)
    createVisible.value = false
    ElMessage.success('转存任务已创建')
    startPolling()
  } finally {
    submitting.value = false
  }
}

function baseName(url) {
  return (url || '').split('?')[0].split('/').filter(Boolean).pop() || ''
}

// 重试：restart 从头开始（清理本地暂存文件重新下载）；resume 从失败步骤开始（复用已下载的文件）
async function doRetry(row, mode) {
  try {
    await retryTransferTask(row.id, mode)
    ElMessage.success(mode === 'resume' ? '已从失败步骤继续' : '已从头开始重试')
    startPolling()
  } catch (e) { /* 失败提示由 request 拦截器统一处理 */ }
}

// 暂停：中止运行中的传输，保留进度与本地暂存文件，之后可“开始”继续
async function doPause(row) {
  try {
    await pauseTransferTask(row.id)
    ElMessage.success(row.status === 'pending' ? '已暂停（原排队任务）' : '已暂停')
    refresh()
  } catch (e) { /* 失败提示由 request 拦截器统一处理 */ }
}

// 开始：继续已暂停的任务（从暂停时所处步骤续跑，已下载数据尽量复用）
async function doStart(row) {
  try {
    await startTransferTask(row.id)
    ElMessage.success('已开始继续任务')
    startPolling()
  } catch (e) { /* 失败提示由 request 拦截器统一处理 */ }
}

// 删除：运行中的会先中止；本地暂存文件与任务记录一并清理
async function doDelete(row) {
  const name = row.fileName || baseName(row.sourceUrl)
  const active = row.status === 'pending' || row.status === 'running'
  try {
    await ElMessageBox.confirm(
      active
        ? `任务「${name}」仍在执行，删除将中止传输并清理本地暂存文件，确定删除？`
        : `确定删除任务「${name}」？本地暂存文件将一并清理。`,
      '删除转存任务',
      { type: 'warning', confirmButtonText: '删除', cancelButtonText: '取消' }
    )
  } catch (e) {
    return // 取消删除
  }
  try {
    await deleteTransferTask(row.id)
    ElMessage.success('任务已删除')
    refresh()
  } catch (e) { /* 失败提示由 request 拦截器统一处理 */ }
}

// 重新下载：已完成任务从头再执行一次（会重新下载并覆盖目标文件）
async function doRedownload(row) {
  const name = row.fileName || baseName(row.sourceUrl)
  try {
    await ElMessageBox.confirm(
      `将重新下载「${name}」并覆盖目标服务器上的同名文件，确定继续？`,
      '重新下载',
      { type: 'warning', confirmButtonText: '重新下载', cancelButtonText: '取消' }
    )
  } catch (e) {
    return // 取消
  }
  try {
    await retryTransferTask(row.id, 'restart')
    ElMessage.success('已开始重新下载')
    startPolling()
  } catch (e) { /* 失败提示由 request 拦截器统一处理 */ }
}

function stepText(step) {
  return { download: '下载', merge: '合并', upload: '转存' }[step] || step
}

function phaseText(row) {
  if (row.status === 'pending') return '排队中'
  if (row.status === 'paused') {
    const step = stepText(row.failedStep)
    return step ? `已暂停（${step}），可点击“开始”继续` : '已暂停，可点击“开始”继续'
  }
  if (row.status === 'success') return '已完成，本地暂存文件已清理'
  if (row.status === 'failed') {
    return (row.failedStep ? `失败于${stepText(row.failedStep)}步骤：` : '失败：') + (row.error || '')
  }
  if (row.sourceType === 'quark_share') {
    const total = row.segments || 0
    const done = row.downloadedSegs || 0
    const cur = total > 0 ? Math.min(done + 1, total) : done
    const ep = row.fileName ? `：${row.fileName}` : ''
    if (row.phase === 'transferring') return `第 ${cur}/${total} 集转存中${ep}（已完成 ${done} 集）`
    return `第 ${cur}/${total} 集下载中${ep}（已完成 ${done} 集）`
  }
  if (row.phase === 'merging') {
    return row.sourceType === 'm3u8' ? '合并 MP4 中…' : '处理中…'
  }
  if (row.phase === 'transferring') {
    if (row.size > 0) return `转存中 ${fmtSize(row.uploaded)} / ${fmtSize(row.size)}`
    return '转存中…'
  }
  // downloading
  if (row.sourceType === 'm3u8') {
    if (row.segments > 0) return `下载分片 ${row.downloadedSegs}/${row.segments}`
    return '下载中…'
  }
  if (row.size > 0) return `下载中 ${fmtSize(row.downloaded)} / ${fmtSize(row.size)}`
  return '下载中…'
}

function statusText(s) {
  return { pending: '排队中', running: '进行中', paused: '已暂停', success: '成功', failed: '失败' }[s] || s
}

function statusTag(s) {
  return { pending: 'info', running: 'warning', paused: 'primary', success: 'success', failed: 'danger' }[s] || 'info'
}

function fmtSize(n) {
  if (n == null || n < 0) return '-'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++ }
  return n.toFixed(i === 0 ? 0 : 1) + ' ' + units[i]
}

function fmtTime(t) {
  if (!t) return '-'
  const d = new Date(t)
  const p = (x) => String(x).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

onMounted(async () => {
  servers.value = (await listServers()) || []
  startPolling()
})

onUnmounted(stopPolling)
</script>
