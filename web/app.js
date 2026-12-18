(() => {
  'use strict';

  const byId = (id) => document.getElementById(id);

  const SAMPLE_PUSH = {
    title: '构建完成',
    body: '项目 demo-app 已构建成功，耗时 42 秒。',
  };

  const SAMPLE_RENDERED_TEXT = [
    '【构建完成】',
    '项目 demo-app 已构建成功，耗时 42 秒。',
    '──────────────',
    '2026-12-18 16:30:00',
  ].join('\n');

  const appState = {
    authenticated: false,
    passwordSet: false,
    step: 1,
    config: null,
    qr: null,
    qrRequestPending: false,
    qrPolling: false,
    tokenVisible: false,
    exampleLanguage: 'curl',
    logs: { items: [], total: 0, offset: 0, limit: 15, loading: false },
    health: { busy: false, lastRequestAt: 0 },
  };

  let configRequestPending = false;
  let tickInProgress = false;
  let toastTimer = 0;

  /* ---------- HTTP and shared helpers ---------- */

  async function api(path, options = {}) {
    const requestInit = {
      method: options.method || 'GET',
      headers: { Accept: 'application/json' },
    };
    if (options.body !== undefined) {
      requestInit.headers['Content-Type'] = 'application/json';
      requestInit.body = JSON.stringify(options.body);
    }
    if (options.token) {
      requestInit.headers.Authorization = 'Bearer ' + options.token;
    }

    let response;
    try {
      response = await fetch(path, requestInit);
    } catch (error) {
      throw new Error('无法连接到网关服务，请确认程序正在运行');
    }

    let responseData = null;
    try {
      responseData = await response.json();
    } catch (error) {
      responseData = null;
    }

    if (response.status === 401 && !path.startsWith('/api/auth/') && path !== '/notific') {
      showLoginScreen('登录已过期，请重新登录');
    }

    if (!response.ok || !responseData || responseData.ok === false) {
      const requestError = new Error(
        (responseData && responseData.error) || `请求失败（HTTP ${response.status}）`
      );
      requestError.status = response.status;
      requestError.data = responseData;
      throw requestError;
    }
    return responseData;
  }

  function showToast(message) {
    const toastElement = byId('toast');
    toastElement.textContent = message;
    toastElement.hidden = false;
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => {
      toastElement.hidden = true;
    }, 2400);
  }

  async function copyText(text) {
    if (!text) return false;
    try {
      if (navigator.clipboard && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
        return true;
      }
    } catch (error) {
      // Fall back to the hidden textarea approach below.
    }
    try {
      const textArea = document.createElement('textarea');
      textArea.value = text;
      textArea.setAttribute('readonly', '');
      textArea.className = 'copy-helper';
      document.body.appendChild(textArea);
      textArea.select();
      const copied = document.execCommand('copy');
      document.body.removeChild(textArea);
      return copied;
    } catch (error) {
      return false;
    }
  }

  async function copyWithToast(text) {
    if (!text) {
      showToast('暂无可复制的内容');
      return;
    }
    const copied = await copyText(text);
    showToast(copied ? '已复制到剪贴板' : '复制失败，请手动选择复制');
  }

  function padTwoDigits(number) {
    return String(number).padStart(2, '0');
  }

  function formatTime(timestamp) {
    if (!timestamp) return '—';
    const date = new Date(timestamp);
    if (Number.isNaN(date.getTime())) return '—';
    return `${date.getFullYear()}-${padTwoDigits(date.getMonth() + 1)}-${padTwoDigits(date.getDate())} ${padTwoDigits(date.getHours())}:${padTwoDigits(date.getMinutes())}:${padTwoDigits(date.getSeconds())}`;
  }

  function indentLines(text, spaces) {
    const prefix = ' '.repeat(spaces);
    return text.split('\n').map((line) => prefix + line).join('\n');
  }

  function showError(elementId, message) {
    const errorElement = byId(elementId);
    errorElement.textContent = message;
    errorElement.hidden = false;
  }

  function hideError(elementId) {
    const errorElement = byId(elementId);
    errorElement.textContent = '';
    errorElement.hidden = true;
  }

  function setButtonState(button, disabled, label) {
    button.disabled = disabled;
    button.textContent = label;
  }

  function setTopStatus(tone, text) {
    const statusPill = byId('top-status');
    statusPill.classList.remove('tone-ok', 'tone-warn', 'tone-off');
    statusPill.classList.add('tone-' + tone);
    byId('top-status-text').textContent = text;
  }

  /* ---------- Authentication ---------- */

  function showAuthScreen(options = {}) {
    appState.authenticated = false;
    if (typeof options.passwordSet === 'boolean') {
      appState.passwordSet = options.passwordSet;
    }

    byId('app-page').hidden = true;
    byId('auth-screen').hidden = false;

    const setupSection = byId('auth-setup-section');
    const loginSection = byId('auth-login-section');
    setupSection.hidden = appState.passwordSet;
    loginSection.hidden = !appState.passwordSet;

    hideError('auth-setup-error');
    hideError('auth-login-error');
    byId('auth-setup-password').value = '';
    byId('auth-setup-confirm').value = '';
    byId('auth-login-password').value = '';

    if (appState.passwordSet) {
      if (options.message) showError('auth-login-error', options.message);
    } else if (options.message) {
      showError('auth-setup-error', options.message);
    }

    const focusTarget = appState.passwordSet
      ? byId('auth-login-password')
      : byId('auth-setup-password');
    window.setTimeout(() => focusTarget.focus(), 0);
  }

  function showLoginScreen(message) {
    showAuthScreen({ passwordSet: true, message });
  }

  async function loadAuthStatus() {
    try {
      const status = await api('/api/auth/status');
      appState.passwordSet = Boolean(status.password_set);
      if (status.authenticated) {
        appState.authenticated = true;
        await enterApp();
      } else {
        showAuthScreen({ passwordSet: appState.passwordSet });
      }
    } catch (error) {
      showAuthScreen({ passwordSet: true, message: error.message });
    }
  }

  async function submitAuthSetup(event) {
    event.preventDefault();
    hideError('auth-setup-error');

    const password = byId('auth-setup-password').value;
    const confirmation = byId('auth-setup-confirm').value;
    if (!password.trim()) {
      showError('auth-setup-error', '密码不能为空或全为空格');
      return;
    }
    if ([...password].length < 6) {
      showError('auth-setup-error', '密码至少需要 6 个字符');
      return;
    }
    if (password !== confirmation) {
      showError('auth-setup-error', '两次输入的密码不一致');
      return;
    }

    const submitButton = byId('auth-setup-button');
    setButtonState(submitButton, true, '正在设置…');
    try {
      await api('/api/auth/setup', { method: 'POST', body: { password } });
      appState.passwordSet = true;
      appState.authenticated = true;
      await enterApp();
      showToast('登录密码已设置');
    } catch (error) {
      showError('auth-setup-error', error.message);
    } finally {
      setButtonState(submitButton, false, '设置密码并进入');
    }
  }

  async function submitAuthLogin(event) {
    event.preventDefault();
    hideError('auth-login-error');

    const passwordInput = byId('auth-login-password');
    const password = passwordInput.value;
    if (!password) {
      showError('auth-login-error', '请输入登录密码');
      return;
    }

    const submitButton = byId('auth-login-button');
    setButtonState(submitButton, true, '正在登录…');
    try {
      await api('/api/auth/login', { method: 'POST', body: { password } });
      passwordInput.value = '';
      appState.passwordSet = true;
      appState.authenticated = true;
      await enterApp();
      showToast('登录成功');
    } catch (error) {
      showError('auth-login-error', error.message);
    } finally {
      setButtonState(submitButton, false, '登录');
    }
  }

  function resetAppState() {
    appState.config = null;
    appState.qrSession = null;
    appState.qrRequestPending = false;
    appState.qrPolling = false;
    appState.tokenVisible = false;
    appState.step = 1;
    appState.logs = { items: [], total: 0, offset: 0, limit: 15, loading: false };
    appState.health = { busy: false, lastRequestAt: 0 };

    byId('logs-body').replaceChildren();
    byId('logs-summary').textContent = '加载中…';
    byId('logs-empty').hidden = true;
    byId('logs-pager').hidden = true;
    byId('logs-clear-button').disabled = true;
    byId('health-checks').replaceChildren();
    byId('health-banner').className = 'health-banner';
    byId('health-icon').textContent = '…';
    byId('health-title').textContent = '正在检测…';
    byId('health-subtitle').textContent = '首次检测会向 QQ 重新获取访问令牌，请稍候。';
    byId('health-last').textContent = '—';
    clearTestResult();
    hideError('manual-error');
    byId('manual-app-secret').value = '';
    renderQrState();
  }

  async function logout() {
    try {
      await api('/api/auth/logout', { method: 'POST' });
    } catch (error) {
      // Clear the local UI even if the request failed.
    }
    resetAppState();
    appState.passwordSet = true;
    showAuthScreen({ passwordSet: true });
  }

  async function enterApp() {
    appState.authenticated = true;
    byId('auth-screen').hidden = true;
    byId('app-page').hidden = false;

    const hashMatch = /^#step-([1-4])$/.exec(window.location.hash);
    const initialStep = hashMatch ? Number(hashMatch[1]) : 1;

    await refreshConfig();
    await syncQrSession();
    // Opening the page should immediately show a usable QR code when no bot is configured.
    if (!appState.config?.configured && appState.qrSession?.state !== 'pending') {
      await startQrSession();
    }
    setStep(initialStep);
  }

  /* ---------- Step navigation ---------- */

  function setStep(step) {
    if (!appState.authenticated) return;
    appState.step = step;

    document.querySelectorAll('.step').forEach((stepButton) => {
      const active = Number(stepButton.dataset.step) === step;
      stepButton.classList.toggle('is-active', active);
      if (active) {
        stepButton.setAttribute('aria-current', 'step');
      } else {
        stepButton.removeAttribute('aria-current');
      }
    });
    document.querySelectorAll('.panel').forEach((panel) => {
      panel.hidden = Number(panel.dataset.panel) !== step;
    });
    try {
      history.replaceState(null, '', '#step-' + step);
    } catch (error) {
      // Ignore history errors in embedded browsers.
    }

    if (step === 1) {
      refreshConfig();
      if (appState.qrSession && appState.qrSession.state === 'pending') {
        pollQrSession();
      } else if (!appState.config?.configured && !appState.qrSession) {
        startQrSession();
      }
    } else if (step === 2) {
      refreshConfig();
      renderApiExample();
    } else if (step === 3) {
      loadLogs();
    } else if (step === 4) {
      runHealth(true);
    }
  }

  /* ---------- Configuration / Step 1 ---------- */

  async function refreshConfig() {
    if (configRequestPending || !appState.authenticated) return;
    configRequestPending = true;
    try {
      const config = await api('/api/config');
      renderConfig(config);
    } catch (error) {
      if (appState.authenticated) setTopStatus('off', '服务不可用');
    } finally {
      configRequestPending = false;
    }
  }

  function renderConfig(config) {
    if (!appState.authenticated) return;
    const previousConfig = appState.config;
    appState.config = config;

    const gateway = config.gateway || { state: 'disabled' };
    if (config.configured && config.recipient_bound) {
      if (gateway.connected) {
        setTopStatus('ok', '已接入 · 在线');
      } else {
        setTopStatus('warn', '已接入 · 重连中');
      }
    } else if (config.configured) {
      setTopStatus('warn', '等待绑定接收人');
    } else {
      setTopStatus('off', '未接入');
    }

    if (config.version) {
      byId('footer-version').textContent = 'qpush v' + config.version;
    }

    byId('onboard-unconfigured').hidden = Boolean(config.configured);
    byId('onboard-configured').hidden = !config.configured;

    if (config.configured) {
      byId('config-bot-name').textContent = config.bot_name || '尚未获取（连接后自动填充）';
      byId('config-app-id').textContent = config.app_id || '—';
      byId('config-secret').textContent = config.secret_set ? '已保存（仅存本机）' : '未保存';
      byId('config-recipient').textContent = config.recipient_openid_masked || '尚未绑定';
      byId('config-recipient').title = config.recipient_openid_masked || '';

      let gatewayText = '未连接';
      if (gateway.state === 'connected') gatewayText = '已连接';
      else if (gateway.state === 'connecting') gatewayText = '连接中…';
      else if (gateway.state === 'reconnecting') gatewayText = '重连中…';
      else if (gateway.state === 'disabled') gatewayText = '未启动';
      byId('config-gateway').textContent = gatewayText;
      byId('config-gateway').title = gateway.last_error || '';

      const badge = byId('connection-badge');
      if (config.recipient_bound) {
        byId('connection-title').textContent = '已接入 QQ 机器人';
        byId('connection-subtitle').textContent = '机器人凭据已保存，推送消息会发送到下方绑定的接收人。';
        badge.textContent = '已接入';
        badge.className = 'badge badge-ok';
      } else {
        byId('connection-title').textContent = '机器人凭据已保存';
        byId('connection-subtitle').textContent = '还需要你给机器人发一条消息，网关才能知道把消息推给谁。';
        badge.textContent = '等待绑定';
        badge.className = 'badge badge-warn';
      }
      byId('waiting-recipient').hidden = Boolean(config.recipient_bound);
      byId('recipient-ready').hidden = !config.recipient_bound;
      byId('reset-recipient-button').hidden = !config.recipient_bound;

      if (previousConfig && previousConfig.configured && !previousConfig.recipient_bound && config.recipient_bound) {
        showToast('接收人绑定成功');
      }
    } else if (appState.qrSession && appState.qrSession.state === 'completed') {
      appState.qrSession = null;
      renderQrState();
    }

    renderApiExample();
  }

  function renderQrState() {
    const qrSession = appState.qrSession || { state: 'none' };
    const placeholder = byId('qr-placeholder');
    const placeholderText = byId('qr-placeholder-text');
    const qrImage = byId('qr-image');
    const qrLoading = byId('qr-loading');
    const statusElement = byId('qr-status');
    const refreshButton = byId('qr-refresh-button');

    const setVisible = (element, visible) => {
      element.hidden = !visible;
    };
    const showPlaceholder = (text) => {
      placeholderText.textContent = text;
      setVisible(placeholder, true);
      setVisible(qrImage, false);
      qrImage.removeAttribute('src');
    };

    if (appState.qrRequestPending) {
      setVisible(placeholder, false);
      setVisible(qrImage, false);
      setVisible(qrLoading, true);
      statusElement.textContent = '正在生成二维码…';
      statusElement.className = 'form-status is-pending';
      refreshButton.hidden = true;
      return;
    }

    if (qrSession.state === 'pending') {
      qrImage.src = qrSession.qr_image;
      setVisible(qrImage, true);
      setVisible(placeholder, false);
      setVisible(qrLoading, false);
      statusElement.textContent = '等待扫码… 请用手机 QQ 扫描二维码';
      statusElement.className = 'form-status is-pending';
      refreshButton.hidden = false;
      refreshButton.disabled = false;
      refreshButton.textContent = '刷新二维码';
    } else if (qrSession.state === 'error') {
      setVisible(qrLoading, false);
      showPlaceholder('二维码生成失败');
      statusElement.textContent = '生成失败：' + (qrSession.error || '未知错误');
      statusElement.className = 'form-status is-error';
      refreshButton.hidden = false;
      refreshButton.disabled = false;
      refreshButton.textContent = '重试';
    } else if (qrSession.state === 'expired') {
      setVisible(qrLoading, false);
      showPlaceholder('二维码已过期');
      statusElement.textContent = '二维码已过期，请刷新后重新扫码';
      statusElement.className = 'form-status is-error';
      refreshButton.hidden = false;
      refreshButton.disabled = false;
      refreshButton.textContent = '刷新二维码';
    } else if (qrSession.state === 'completed') {
      setVisible(qrLoading, false);
      showPlaceholder('扫码成功');
      statusElement.textContent = '扫码成功，机器人已接入';
      statusElement.className = 'form-status is-ok';
      refreshButton.hidden = true;
    } else {
      setVisible(qrLoading, false);
      showPlaceholder('二维码加载中');
      statusElement.textContent = '正在生成二维码…';
      statusElement.className = 'form-status is-pending';
      refreshButton.hidden = true;
    }
  }

  async function syncQrSession() {
    try {
      const qrSession = await api('/api/onboard/qr');
      if (qrSession.state && qrSession.state !== 'none') {
        appState.qrSession = qrSession;
        renderQrState();
        if (qrSession.state === 'completed') {
          await refreshConfig();
        }
      }
    } catch (error) {
      // The QR session is optional until the user starts one.
    }
  }

  async function startQrSession() {
    if (appState.qrRequestPending) return;
    appState.qrRequestPending = true;
    renderQrState();
    try {
      const qrSession = await api('/api/onboard/qr', { method: 'POST' });
      appState.qrSession = qrSession;
    } catch (error) {
      appState.qrSession = { state: 'error', error: error.message };
    } finally {
      appState.qrRequestPending = false;
      renderQrState();
    }
  }

  async function pollQrSession() {
    if (appState.qrPolling || appState.qrRequestPending) return;
    if (!appState.qrSession || appState.qrSession.state !== 'pending') return;
    appState.qrPolling = true;
    try {
      const qrSession = await api('/api/onboard/qr');
      appState.qrSession = qrSession;
      renderQrState();
      if (qrSession.state === 'completed') {
        showToast('扫码成功，机器人已接入');
        await refreshConfig();
      }
    } catch (error) {
      // Keep showing the QR image on transient polling failures.
    } finally {
      appState.qrPolling = false;
    }
  }

  async function submitManualForm(event) {
    event.preventDefault();
    hideError('manual-error');

    const appID = byId('manual-app-id').value.trim();
    const appSecret = byId('manual-app-secret').value.trim();
    if (!appID || !appSecret) {
      showError('manual-error', '请填写 AppID 和 AppSecret');
      return;
    }

    const submitButton = byId('manual-submit-button');
    setButtonState(submitButton, true, '正在验证…');
    try {
      const result = await api('/api/onboard/manual', {
        method: 'POST',
        body: { app_id: appID, app_secret: appSecret },
      });
      byId('manual-app-secret').value = '';
      appState.qrSession = null;
      showToast(result.needs_recipient ? '凭据已验证，请向机器人发送一条消息完成绑定' : '机器人接入成功');
      await refreshConfig();
    } catch (error) {
      showError('manual-error', error.message);
    } finally {
      setButtonState(submitButton, false, '保存并验证');
    }
  }

  async function resetRecipientBinding() {
    const confirmed = window.confirm('确定要重新绑定接收人吗？\n\n清除后，请用手机 QQ 向机器人发送任意消息，下一位发送者将成为接收人。');
    if (!confirmed) return;
    try {
      await api('/api/recipient/reset', { method: 'POST' });
      appState.qrSession = null;
      showToast('已清除接收人，请向机器人发送一条消息');
      await refreshConfig();
    } catch (error) {
      showToast(error.message);
    }
  }

  async function unbindBot() {
    const confirmed = window.confirm('确定要解绑当前 QQ 机器人吗？\n\n机器人凭据和接收人会被清除，历史发送记录会保留。');
    if (!confirmed) return;
    try {
      await api('/api/unbind', { method: 'POST' });
      appState.qrSession = null;
      appState.qrRequestPending = false;
      renderQrState();
      showToast('已解绑，正在生成新的二维码');
      await refreshConfig();
      await startQrSession();
    } catch (error) {
      showToast(error.message);
    }
  }

  /* ---------- Step 2: Push API ---------- */

  function apiEndpoint() {
    return window.location.origin + '/notific';
  }

  function currentToken() {
    return appState.config && appState.config.api_key ? appState.config.api_key : '';
  }

  function buildApiExample(language) {
    const endpointURL = apiEndpoint();
    const token = currentToken() || '<YOUR_API_TOKEN>';

    if (language === 'python') {
      const payloadJSON = JSON.stringify(SAMPLE_PUSH, null, 2);
      return [
        'import requests',
        '',
        'response = requests.post(',
        `    "${endpointURL}",`,
        `    headers={"Authorization": "Bearer ${token}"},`,
        `    json=${indentLines(payloadJSON, 4).trimStart()},`,
        '    timeout=20,',
        ')',
        'print(response.status_code, response.text)',
      ].join('\n');
    }

    if (language === 'node') {
      const payloadJSON = JSON.stringify(SAMPLE_PUSH, null, 2);
      return [
        `const payload = ${payloadJSON};`,
        '',
        `fetch("${endpointURL}", {`,
        '  method: "POST",',
        '  headers: {',
        `    "Authorization": "Bearer ${token}",`,
        '    "Content-Type": "application/json",',
        '  },',
        '  body: JSON.stringify(payload),',
        '})',
        '  .then(async (response) => console.log(response.status, await response.text()))',
        '  .catch(console.error);',
      ].join('\n');
    }

    const payloadJSON = JSON.stringify(SAMPLE_PUSH, null, 2);
    return [
      `curl -X POST "${endpointURL}" \\`,
      `  -H "Authorization: Bearer ${token}" \\`,
      '  -H "Content-Type: application/json" \\',
      `  -d '${payloadJSON}'`,
    ].join('\n');
  }

  function renderApiExample() {
    byId('api-endpoint').textContent = apiEndpoint();
    byId('message-preview').textContent = SAMPLE_RENDERED_TEXT;

    const config = appState.config;
    if (!config) return;

    const token = config.api_key || '';
    byId('api-token').textContent = appState.tokenVisible && token ? token : '•'.repeat(28);
    byId('toggle-token-button').textContent = appState.tokenVisible ? '隐藏' : '显示';
    byId('api-example').textContent = buildApiExample(appState.exampleLanguage);
  }

  async function regenerateToken() {
    const confirmed = window.confirm('确定要重置访问令牌吗？\n\n重置后旧令牌立即失效，所有使用旧令牌的自动化任务都需要更新。登录密码不会改变。');
    if (!confirmed) return;
    try {
      const result = await api('/api/apikey/regenerate', { method: 'POST' });
      if (appState.config) appState.config.api_key = result.api_key;
      renderApiExample();
      showToast('访问令牌已重置');
    } catch (error) {
      showToast(error.message);
    }
  }

  /* ---------- Step 3: Delivery logs ---------- */

  async function loadLogs() {
    if (appState.logs.loading) return;
    appState.logs.loading = true;
    try {
      const responseData = await api(`/api/messages?limit=${appState.logs.limit}&offset=${appState.logs.offset}`);
      appState.logs.items = responseData.items || [];
      appState.logs.total = responseData.total || 0;
      renderLogs();
    } catch (error) {
      byId('logs-summary').textContent = '加载失败：' + error.message;
    } finally {
      appState.logs.loading = false;
    }
  }

  async function deleteMessageRecord(messageID, titleText) {
    const confirmed = window.confirm(`确定要删除这条发送记录吗？\n\n${titleText}`);
    if (!confirmed) return;
    try {
      await api(`/api/messages/${messageID}`, { method: 'DELETE' });
      if (appState.logs.items.length === 1 && appState.logs.offset > 0) {
        appState.logs.offset = Math.max(0, appState.logs.offset - appState.logs.limit);
      }
      showToast('发送记录已删除');
      await loadLogs();
    } catch (error) {
      showToast(error.message);
    }
  }

  async function clearMessageRecords() {
    const confirmed = window.confirm(`确定要清空全部 ${appState.logs.total} 条发送记录吗？\n\n清空后无法恢复。`);
    if (!confirmed) return;
    try {
      const result = await api('/api/messages', { method: 'DELETE' });
      appState.logs.offset = 0;
      showToast(`已清空 ${result.deleted || 0} 条发送记录`);
      await loadLogs();
    } catch (error) {
      showToast(error.message);
    }
  }

  function createTableCell(text, className) {
    const cell = document.createElement('td');
    cell.textContent = text;
    if (className) cell.className = className;
    return cell;
  }

  function renderLogs() {
    const logs = appState.logs;
    const tableBody = byId('logs-body');
    tableBody.replaceChildren();

    byId('logs-summary').textContent = logs.total > 0 ? `共 ${logs.total} 条记录` : '暂无记录';
    byId('logs-empty').hidden = logs.items.length > 0;
    byId('logs-pager').hidden = logs.total <= logs.limit;
    byId('logs-clear-button').disabled = logs.total === 0;

    const currentPage = Math.floor(logs.offset / logs.limit) + 1;
    const totalPages = Math.max(1, Math.ceil(logs.total / logs.limit));
    byId('logs-page').textContent = `第 ${currentPage} / ${totalPages} 页`;
    byId('logs-prev-button').disabled = logs.offset <= 0;
    byId('logs-next-button').disabled = logs.offset + logs.limit >= logs.total;

    logs.items.forEach((message) => {
      const row = document.createElement('tr');
      row.appendChild(createTableCell(formatTime(message.created_at), 'nowrap'));

      const statusCell = document.createElement('td');
      const statusBadge = document.createElement('span');
      statusBadge.className = 'badge ' + (message.status === 'sent' ? 'badge-ok' : 'badge-fail');
      statusBadge.textContent = message.status === 'sent' ? '成功' : '失败';
      statusCell.appendChild(statusBadge);
      row.appendChild(statusCell);

      const firstLine = (message.content || '').split('\n').map((line) => line.trim()).find(Boolean) || '';
      const titleText = message.title || firstLine.replace(/^#+\s*/, '') || '（无标题）';
      const titleCell = document.createElement('td');
      titleCell.className = 'cell-preview';
      const titleSpan = document.createElement('span');
      titleSpan.textContent = titleText;
      titleSpan.title = titleText;
      titleCell.appendChild(titleSpan);
      row.appendChild(titleCell);

      const messageIDCell = createTableCell(message.qq_msg_id || '—', 'mono cell-id');
      messageIDCell.title = message.qq_msg_id || '';
      row.appendChild(messageIDCell);

      row.appendChild(createTableCell((message.duration_ms || 0) + ' ms', 'nowrap'));

      const actionCell = document.createElement('td');
      actionCell.className = 'cell-action';
      const detailButton = document.createElement('button');
      detailButton.type = 'button';
      detailButton.className = 'btn btn-link';
      detailButton.textContent = '详情';
      detailButton.setAttribute('aria-expanded', 'false');
      actionCell.appendChild(detailButton);

      const deleteButton = document.createElement('button');
      deleteButton.type = 'button';
      deleteButton.className = 'btn btn-link btn-link-danger';
      deleteButton.textContent = '删除';
      deleteButton.addEventListener('click', () => deleteMessageRecord(message.id, titleText));
      actionCell.appendChild(deleteButton);
      row.appendChild(actionCell);

      const detailRow = document.createElement('tr');
      detailRow.className = 'detail-row';
      detailRow.hidden = true;
      const detailCell = document.createElement('td');
      detailCell.colSpan = 6;
      const detailBox = document.createElement('div');
      detailBox.className = 'detail-box';

      const messageTextLabel = document.createElement('div');
      messageTextLabel.className = 'detail-label';
      messageTextLabel.textContent = '发送的纯文本（网关生成）';
      const messageTextPreview = document.createElement('pre');
      messageTextPreview.className = 'detail-pre';
      messageTextPreview.textContent = message.content || '';
      detailBox.appendChild(messageTextLabel);
      detailBox.appendChild(messageTextPreview);

      if (message.error) {
        const errorLabel = document.createElement('div');
        errorLabel.className = 'detail-label';
        errorLabel.textContent = '错误信息';
        const errorPreview = document.createElement('pre');
        errorPreview.className = 'detail-pre detail-error';
        errorPreview.textContent = message.error;
        detailBox.appendChild(errorLabel);
        detailBox.appendChild(errorPreview);
      }

      detailCell.appendChild(detailBox);
      detailRow.appendChild(detailCell);

      detailButton.addEventListener('click', () => {
        detailRow.hidden = !detailRow.hidden;
        const expanded = !detailRow.hidden;
        detailButton.setAttribute('aria-expanded', String(expanded));
        detailButton.textContent = expanded ? '收起' : '详情';
      });

      tableBody.appendChild(row);
      tableBody.appendChild(detailRow);
    });
  }

  /* ---------- Step 4: Health ---------- */

  function clearTestResult() {
    const resultElement = byId('health-test-result');
    resultElement.hidden = true;
    resultElement.textContent = '';
    resultElement.className = 'test-result';
  }

  async function runHealth(probe) {
    if (appState.health.busy || !appState.authenticated) return;
    appState.health.busy = true;

    const probeButton = byId('health-probe-button');
    if (probe) {
      clearTestResult();
      setButtonState(probeButton, true, '检测中…');
    }

    try {
      const healthData = await api('/api/health' + (probe ? '?probe=1' : ''));
      renderHealth(healthData);
    } catch (error) {
      if (appState.authenticated) renderHealthError(error.message);
    } finally {
      appState.health.busy = false;
      appState.health.lastRequestAt = Date.now();
      if (probe) {
        setButtonState(probeButton, false, '重新检测');
      }
    }
  }

  function renderHealth(health) {
    const healthy = Boolean(health.healthy);
    byId('health-banner').className = 'health-banner ' + (healthy ? 'is-ok' : 'is-bad');
    byId('health-icon').textContent = healthy ? '✓' : '!';
    byId('health-title').textContent = healthy ? '运行正常' : '存在异常';
    byId('health-subtitle').textContent =
      (healthy ? '全部检查通过，推送链路可用' : '有检查项未通过，请查看下方详情') +
      ' · 检测时间 ' + formatTime(health.time);

    const checksContainer = byId('health-checks');
    checksContainer.replaceChildren();
    (health.checks || []).forEach((check) => {
      const checkCard = document.createElement('div');
      checkCard.className = 'check-card ' + (check.ok ? 'is-ok' : 'is-bad');

      const checkIcon = document.createElement('span');
      checkIcon.className = 'check-icon';
      checkIcon.setAttribute('aria-hidden', 'true');
      checkIcon.textContent = check.ok ? '✓' : '✗';

      const checkBody = document.createElement('div');
      const checkName = document.createElement('div');
      checkName.className = 'check-name';
      checkName.textContent = check.name;
      const checkDetail = document.createElement('div');
      checkDetail.className = 'check-detail';
      checkDetail.textContent = check.detail;
      checkBody.appendChild(checkName);
      checkBody.appendChild(checkDetail);

      checkCard.appendChild(checkIcon);
      checkCard.appendChild(checkBody);
      checksContainer.appendChild(checkCard);
    });

    const lastMessageContainer = byId('health-last');
    lastMessageContainer.replaceChildren();
    const lastMessage = health.last_message;
    if (!lastMessage) {
      lastMessageContainer.textContent = '还没有发送记录。';
      lastMessageContainer.className = 'muted';
    } else {
      lastMessageContainer.className = '';
      const metaLine = document.createElement('div');
      metaLine.className = 'last-line';
      const statusBadge = document.createElement('span');
      statusBadge.className = 'badge ' + (lastMessage.status === 'sent' ? 'badge-ok' : 'badge-fail');
      statusBadge.textContent = lastMessage.status === 'sent' ? '成功' : '失败';
      const timeText = document.createElement('span');
      timeText.textContent = formatTime(lastMessage.created_at);
      const durationText = document.createElement('span');
      durationText.className = 'muted';
      durationText.textContent = '耗时 ' + (lastMessage.duration_ms || 0) + ' ms';
      metaLine.appendChild(statusBadge);
      metaLine.appendChild(timeText);
      metaLine.appendChild(durationText);
      lastMessageContainer.appendChild(metaLine);

      const messageIDLine = document.createElement('div');
      messageIDLine.className = 'last-id';
      messageIDLine.textContent = lastMessage.qq_msg_id ? 'QQ 消息 ID：' + lastMessage.qq_msg_id : 'QQ 消息 ID：—';
      lastMessageContainer.appendChild(messageIDLine);

      if (lastMessage.error) {
        const errorLine = document.createElement('div');
        errorLine.className = 'last-error';
        errorLine.textContent = lastMessage.error;
        lastMessageContainer.appendChild(errorLine);
      }
    }

    if (health.version) {
      byId('footer-version').textContent = 'qpush v' + health.version;
    }
  }

  function renderHealthError(message) {
    byId('health-banner').className = 'health-banner is-bad';
    byId('health-icon').textContent = '!';
    byId('health-title').textContent = '检测失败';
    byId('health-subtitle').textContent = message;
    byId('health-checks').replaceChildren();
  }

  async function sendTestMessage() {
    const testButton = byId('health-test-button');
    const resultElement = byId('health-test-result');

    if (!appState.config) await refreshConfig();
    const config = appState.config;
    if (!config || !config.api_key) {
      resultElement.hidden = false;
      resultElement.className = 'test-result is-error';
      resultElement.textContent = '无法读取访问令牌，请刷新页面后重试。';
      return;
    }
    if (!config.configured || !config.recipient_bound) {
      resultElement.hidden = false;
      resultElement.className = 'test-result is-error';
      resultElement.textContent = '请先完成机器人接入并绑定接收人，再发送测试消息。';
      return;
    }

    setButtonState(testButton, true, '发送中…');
    resultElement.hidden = false;
    resultElement.className = 'test-result';
    resultElement.textContent = '正在通过推送 API 发送测试消息…';

    try {
      const result = await api('/notific', {
        method: 'POST',
        token: config.api_key,
        body: SAMPLE_PUSH,
      });
      resultElement.className = 'test-result is-ok';
      resultElement.textContent = `测试消息已发送（记录 #${result.id}，耗时 ${result.duration_ms || 0} ms）`;
      showToast('测试消息已发送，请查看 QQ');
      appState.logs.offset = 0;
    } catch (error) {
      resultElement.className = 'test-result is-error';
      resultElement.textContent = '发送失败：' + error.message;
    } finally {
      setButtonState(testButton, false, '发送测试消息');
    }
    await runHealth(false);
  }

  /* ---------- Event binding and polling ---------- */

  function bindEvents() {
    document.querySelectorAll('.step').forEach((stepButton) => {
      stepButton.addEventListener('click', () => setStep(Number(stepButton.dataset.step)));
    });

    byId('auth-setup-form').addEventListener('submit', submitAuthSetup);
    byId('auth-login-form').addEventListener('submit', submitAuthLogin);
    byId('logout-button').addEventListener('click', logout);

    byId('qr-refresh-button').addEventListener('click', startQrSession);
    byId('manual-form').addEventListener('submit', submitManualForm);
    byId('reset-recipient-button').addEventListener('click', resetRecipientBinding);
    byId('unbind-button').addEventListener('click', unbindBot);

    byId('copy-endpoint-button').addEventListener('click', () => copyWithToast(apiEndpoint()));
    byId('copy-token-button').addEventListener('click', () => copyWithToast(currentToken()));
    byId('copy-example-button').addEventListener('click', () => copyWithToast(byId('api-example').textContent));
    byId('toggle-token-button').addEventListener('click', () => {
      appState.tokenVisible = !appState.tokenVisible;
      renderApiExample();
    });
    byId('regenerate-token-button').addEventListener('click', regenerateToken);

    document.querySelectorAll('.tab').forEach((tabButton) => {
      tabButton.addEventListener('click', () => {
        appState.exampleLanguage = tabButton.dataset.language;
        document.querySelectorAll('.tab').forEach((otherTab) => {
          const active = otherTab === tabButton;
          otherTab.classList.toggle('is-active', active);
          otherTab.setAttribute('aria-selected', String(active));
        });
        renderApiExample();
      });
    });

    byId('logs-refresh-button').addEventListener('click', loadLogs);
    byId('logs-clear-button').addEventListener('click', clearMessageRecords);
    byId('logs-prev-button').addEventListener('click', () => {
      appState.logs.offset = Math.max(0, appState.logs.offset - appState.logs.limit);
      loadLogs();
    });
    byId('logs-next-button').addEventListener('click', () => {
      if (appState.logs.offset + appState.logs.limit < appState.logs.total) {
        appState.logs.offset += appState.logs.limit;
        loadLogs();
      }
    });

    byId('health-probe-button').addEventListener('click', () => runHealth(true));
    byId('health-test-button').addEventListener('click', sendTestMessage);
  }

  async function tick() {
    if (tickInProgress || document.hidden || !appState.authenticated) return;
    tickInProgress = true;
    try {
      if (appState.step === 1) {
        if (appState.qrSession && appState.qrSession.state === 'pending' && !appState.qrRequestPending) {
          await pollQrSession();
        }
        if (appState.config && appState.config.configured) {
          await refreshConfig();
        }
      } else if (appState.step === 4) {
        if (Date.now() - appState.health.lastRequestAt >= 4500) {
          await runHealth(false);
        }
      }
    } finally {
      tickInProgress = false;
    }
  }

  async function init() {
    bindEvents();
    renderQrState();
    window.setInterval(tick, 2000);
    await loadAuthStatus();
  }

  init();
})();
