import {
  createContext,
  useContext,
  useEffect,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent,
  type ReactNode,
} from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowUpRight, Check, Eye, EyeOff, Info, ShieldAlert, User, X } from 'lucide-react';
import { ApiError, apiErrorMessage, request } from '../api/client';
import { ConfirmModal } from './ConfirmModal';
import { InlineNotice } from './InlineNotice';
import { RcdBrandMark } from './RcdBrandMark';
import './AuthGate.css';

interface Session {
  authenticated: boolean;
  username?: string;
  password_change_required?: boolean;
}

type FeedbackTone = 'info' | 'warning' | 'error';
type FieldErrorKind = 'credentials' | 'current' | 'new-password' | 'confirm' | null;
type RuleState = 'idle' | 'ok' | 'bad';

interface AuthFeedback {
  tone: FeedbackTone;
  text: string;
  role: 'status' | 'alert';
}

const AuthContext = createContext<{ username: string; logout: () => void; change: () => void } | null>(null);

const utf8Encoder = typeof TextEncoder !== 'undefined' ? new TextEncoder() : null;

function utf8ByteLength(value: string): number {
  if (utf8Encoder) return utf8Encoder.encode(value).length;
  let bytes = 0;
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x80) bytes += 1;
    else if (code < 0x800) bytes += 2;
    else if (code >= 0xd800 && code <= 0xdbff && i + 1 < value.length) {
      bytes += 4;
      i += 1;
    } else {
      bytes += 3;
    }
  }
  return bytes;
}

function ArchitectureTopologySvg() {
  return (
    <svg
      className="login-topology-svg"
      viewBox="0 0 520 176"
      fill="none"
      aria-hidden="true"
      focusable="false"
    >
      <path d="M104 37 C146 37 154 78 198 78" stroke="#37506e" strokeWidth="1.5" strokeDasharray="4 4" />
      <path d="M104 139 C146 139 154 98 198 98" stroke="#37506e" strokeWidth="1.5" strokeDasharray="4 4" />
      <path d="M322 96 C364 96 372 120 416 120" stroke="#37506e" strokeWidth="1.5" strokeDasharray="4 4" />
      <path d="M104 88 H198" stroke="#59c7ff" strokeWidth="2" />
      <path d="M322 80 C364 80 372 56 416 56" stroke="#59c7ff" strokeWidth="2" />
      <rect x="16" y="22" width="88" height="30" rx="4" fill="#0c1520" stroke="#25374d" strokeWidth="1.2" />
      <rect x="16" y="73" width="88" height="30" rx="4" fill="#102133" stroke="#59c7ff" strokeWidth="1.4" />
      <rect x="16" y="124" width="88" height="30" rx="4" fill="#0c1520" stroke="#25374d" strokeWidth="1.2" />
      <rect x="198" y="40" width="124" height="96" rx="5" fill="#0d1927" stroke="#37506e" strokeWidth="1.4" />
      <rect x="198" y="40" width="124" height="3" rx="1.5" fill="#59c7ff" />
      <rect x="216" y="98" width="88" height="24" rx="3" fill="#08111b" stroke="#25374d" strokeWidth="1.1" />
      <rect x="416" y="41" width="88" height="30" rx="4" fill="#102133" stroke="#59c7ff" strokeWidth="1.4" />
      <rect x="416" y="105" width="88" height="30" rx="4" fill="#0c1520" stroke="#25374d" strokeWidth="1.2" />
      <circle cx="104" cy="88" r="2.8" fill="#59c7ff" />
      <circle cx="198" cy="88" r="2.8" fill="#59c7ff" />
      <circle cx="322" cy="80" r="2.8" fill="#59c7ff" />
      <circle cx="416" cy="56" r="2.8" fill="#59c7ff" />
      <text x="60" y="41" textAnchor="middle" className="topo-code topo-code-muted">SRC 01</text>
      <text x="60" y="92" textAnchor="middle" className="topo-code topo-code-active">SRC 02</text>
      <text x="60" y="143" textAnchor="middle" className="topo-code topo-code-muted">SRC 03</text>
      <text x="260" y="74" textAnchor="middle" className="topo-code topo-code-accent">RCD CORE</text>
      <text x="260" y="114" textAnchor="middle" className="topo-code topo-code-sub">CALC</text>
      <text x="460" y="60" textAnchor="middle" className="topo-code topo-code-active">OPC UA</text>
      <text x="460" y="124" textAnchor="middle" className="topo-code topo-code-muted">SCADA</text>
    </svg>
  );
}

function RuleChip({ state, label }: { state: RuleState; label: string }) {
  return (
    <li className={`login-rule-chip${state === 'ok' ? ' is-ok' : state === 'bad' ? ' is-bad' : ''}`}>
      {state === 'ok' ? (
        <Check aria-hidden="true" size={12} strokeWidth={2.5} />
      ) : state === 'bad' ? (
        <X aria-hidden="true" size={12} strokeWidth={2.5} />
      ) : (
        <span className="login-rule-chip-dot" aria-hidden="true" />
      )}
      <span>{label}</span>
    </li>
  );
}

export function AuthAccount() {
  const auth = useContext(AuthContext);
  if (!auth) return null;
  return (
    <div className="auth-account">
      <span className="auth-account-user" title={auth.username}>
        <User aria-hidden="true" size={14} />
        <span className="auth-account-name">{auth.username}</span>
      </span>
      <span className="auth-account-sep" aria-hidden="true" />
      <button type="button" onClick={auth.change}>修改密码</button>
      <span className="auth-account-sep" aria-hidden="true" />
      <button type="button" onClick={auth.logout}>退出登录</button>
    </div>
  );
}

export function AuthGate({ children }: { children: ReactNode }) {
  const client = useQueryClient();
  const [session, setSession] = useState<Session>();
  const [checking, setChecking] = useState(true);
  const [checkError, setCheckError] = useState('');
  const [authAlert, setAuthAlert] = useState('');
  const [feedback, setFeedback] = useState<AuthFeedback | null>(null);
  const [fieldError, setFieldError] = useState<FieldErrorKind>(null);
  const [changing, setChanging] = useState(false);
  const [busy, setBusy] = useState(false);
  const [pendingAction, setPendingAction] = useState<'logout' | 'change' | null>(null);
  const [logoutBusy, setLogoutBusy] = useState(false);
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [newPassword, setNewPassword] = useState('');
  const [confirm, setConfirm] = useState('');
  const [showPassword, setShowPassword] = useState(false);
  const [showNewPassword, setShowNewPassword] = useState(false);
  const [showConfirmPassword, setShowConfirmPassword] = useState(false);
  const [capsLock, setCapsLock] = useState(false);
  const [focusTick, setFocusTick] = useState(0);

  const usernameRef = useRef<HTMLInputElement | null>(null);
  const passwordRef = useRef<HTMLInputElement | null>(null);
  const newPasswordRef = useRef<HTMLInputElement | null>(null);
  const confirmRef = useRef<HTMLInputElement | null>(null);
  // Bumped whenever a login, logout, password change or expiry completes. A periodic check
  // started before that answers for an older cookie and must not overwrite the newer state.
  const generation = useRef(0);
  const sessionRef = useRef<Session | undefined>(undefined);
  const focusIntent = useRef<'auto' | 'select-password' | null>(null);
  const prevViewKey = useRef('');

  const resetVisibility = () => {
    setShowPassword(false);
    setShowNewPassword(false);
    setShowConfirmPassword(false);
  };

  const updateSession = (next: Session) => {
    sessionRef.current = next;
    setSession(next);
  };

  const clear = () => {
    generation.current += 1;
    client.clear();
    window.dispatchEvent(new Event('rcd-auth-cleared'));
  };

  const check = async () => {
    const started = generation.current;
    setChecking(true);
    try {
      const value = await request('/auth/session') as Session;
      if (started !== generation.current) return;
      const previous = sessionRef.current;
      const changed = !previous
        || previous.authenticated !== value.authenticated
        || Boolean(previous.password_change_required) !== Boolean(value.password_change_required)
        || previous.username !== value.username;
      if (!value.authenticated) {
        clear();
        setChanging(false);
      }
      updateSession(value);
      setCheckError('');
      if (changed) {
        setAuthAlert('');
        setFeedback(null);
        setFieldError(null);
      }
      setChecking(false);
    } catch (reason) {
      if (started !== generation.current) return;
      setChecking(false);
      const message = apiErrorMessage(reason);
      if (!sessionRef.current) {
        setCheckError(message);
      } else if (sessionRef.current.authenticated && !sessionRef.current.password_change_required) {
        setAuthAlert(message);
      } else {
        setFeedback({ tone: 'error', text: message, role: 'alert' });
      }
    }
  };

  useEffect(() => {
    void check();
    const expired = () => {
      clear();
      updateSession({ authenticated: false });
      setPassword('');
      setNewPassword('');
      setConfirm('');
      setChanging(false);
      setPendingAction(null);
      setAuthAlert('');
      setCheckError('');
      setFieldError(null);
      setCapsLock(false);
      resetVisibility();
      setFeedback({ tone: 'warning', text: '会话已过期，请重新登录。', role: 'status' });
    };
    const passwordChangeRequired = () => {
      clear();
      setPassword('');
      setNewPassword('');
      setConfirm('');
      setAuthAlert('');
      setCheckError('');
      setFeedback(null);
      setFieldError(null);
      setPendingAction(null);
      setCapsLock(false);
      resetVisibility();
      updateSession({ authenticated: true, username: sessionRef.current?.username, password_change_required: true });
      void check();
    };
    window.addEventListener('rcd-auth-expired', expired);
    window.addEventListener('rcd-auth-password-change-required', passwordChangeRequired);
    return () => {
      window.removeEventListener('rcd-auth-expired', expired);
      window.removeEventListener('rcd-auth-password-change-required', passwordChangeRequired);
    };
  }, []);

  const performLogout = async () => {
    setLogoutBusy(true);
    try {
      await request('/auth/logout', { method: 'POST' });
      clear();
      updateSession({ authenticated: false });
      setChanging(false);
      setPendingAction(null);
      setPassword('');
      setNewPassword('');
      setConfirm('');
      setAuthAlert('');
      setCheckError('');
      setFeedback(null);
      setFieldError(null);
      setCapsLock(false);
      resetVisibility();
    } catch (reason) {
      const message = apiErrorMessage(reason);
      setPendingAction(null);
      if (sessionRef.current?.authenticated && !changing && !sessionRef.current.password_change_required) {
        setAuthAlert(message);
      } else {
        setFeedback({ tone: 'error', text: message, role: 'alert' });
      }
    } finally {
      setLogoutBusy(false);
    }
  };

  const forcedChange = Boolean(session?.password_change_required);
  const changeMode = Boolean(changing || forcedChange);
  const pollActive = Boolean(session?.authenticated && !changeMode);

  useEffect(() => {
    if (!pollActive) return;
    const timer = window.setInterval(() => void check(), 60_000);
    return () => window.clearInterval(timer);
  }, [pollActive]);

  const showAuthForm = Boolean(session && (!session.authenticated || changeMode));
  const authViewKey = showAuthForm ? (changeMode ? 'change' : 'login') : '';

  useEffect(() => {
    if (authViewKey !== prevViewKey.current) {
      prevViewKey.current = authViewKey;
      resetVisibility();
      setCapsLock(false);
      focusIntent.current = authViewKey ? 'auto' : null;
    }
    if (!authViewKey || busy) return;
    const intent = focusIntent.current;
    if (!intent) return;
    focusIntent.current = null;
    if (intent === 'select-password') {
      const input = passwordRef.current;
      if (input) {
        input.focus();
        input.select();
      }
      return;
    }
    if (authViewKey === 'change') {
      passwordRef.current?.focus();
      return;
    }
    if (usernameRef.current && usernameRef.current.value.trim().length === 0) {
      usernameRef.current.focus();
    } else {
      passwordRef.current?.focus();
    }
  }, [authViewKey, busy, focusTick]);

  const handlePasswordKeyEvent = (event: KeyboardEvent<HTMLInputElement>) => {
    if (typeof event.getModifierState === 'function') {
      setCapsLock(event.getModifierState('CapsLock'));
    }
  };

  const newPasswordBytes = changeMode ? utf8ByteLength(newPassword) : 0;
  const lengthRuleState: RuleState = newPassword.length === 0
    ? 'idle'
    : (newPasswordBytes >= 8 && newPasswordBytes <= 128 ? 'ok' : 'bad');
  const diffRuleState: RuleState = newPassword.length === 0 || password.length === 0
    ? 'idle'
    : (newPassword !== password ? 'ok' : 'bad');
  const confirmRuleState: RuleState = confirm.length === 0
    ? 'idle'
    : (newPassword === confirm ? 'ok' : 'bad');

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    resetVisibility();
    setFeedback(null);
    setFieldError(null);

    if (changeMode) {
      const bytes = utf8ByteLength(newPassword);
      if (bytes < 8 || bytes > 128) {
        setFieldError('new-password');
        setFeedback({
          tone: 'error',
          text: `新密码长度须为 8～128 字节（当前 UTF-8 编码为 ${bytes} 字节）。`,
          role: 'alert',
        });
        newPasswordRef.current?.focus();
        return;
      }
      if (newPassword === password) {
        setFieldError('new-password');
        setFeedback({
          tone: 'error',
          text: '新密码不能与原密码相同。',
          role: 'alert',
        });
        newPasswordRef.current?.focus();
        return;
      }
      if (newPassword !== confirm) {
        setFieldError('confirm');
        setFeedback({
          tone: 'error',
          text: '两次输入的新密码不一致。',
          role: 'alert',
        });
        confirmRef.current?.focus();
        return;
      }
    }

    setBusy(true);
    try {
      if (changeMode) {
        await request('/auth/password', {
          method: 'POST',
          body: JSON.stringify({ current_password: password, new_password: newPassword }),
        });
        clear();
        updateSession({ authenticated: false });
        setChanging(false);
        setPassword('');
        setNewPassword('');
        setConfirm('');
        setCapsLock(false);
        setFeedback({ tone: 'info', text: '密码已修改，请重新登录。', role: 'status' });
      } else {
        const value = await request('/auth/login', {
          method: 'POST',
          body: JSON.stringify({ username, password }),
        }) as Session;
        clear();
        setPassword('');
        setNewPassword('');
        setConfirm('');
        setCapsLock(false);
        updateSession(value);
      }
    } catch (reason) {
      if (reason instanceof ApiError) {
        if (reason.code === 'login_rate_limited') {
          setFeedback({
            tone: 'warning',
            text: changeMode
              ? '操作过于频繁，已进入安全冷却，请等待约 1 分钟后再试。'
              : '登录尝试过于频繁，已进入安全冷却，请等待约 1 分钟后再试，避免连续提交。',
            role: 'alert',
          });
        } else if (reason.code === 'login_busy') {
          setFeedback({
            tone: 'warning',
            text: '当前验证通道繁忙，请稍候数秒后再试。',
            role: 'alert',
          });
        } else if (reason.code === 'session_limit') {
          setFeedback({
            tone: 'warning',
            text: apiErrorMessage(reason),
            role: 'alert',
          });
        } else {
          setFeedback({ tone: 'error', text: apiErrorMessage(reason), role: 'alert' });
          if (reason.status === 401) {
            setFieldError(changeMode ? 'current' : 'credentials');
            focusIntent.current = 'select-password';
            setFocusTick((tick) => tick + 1);
          }
        }
      } else {
        setFeedback({ tone: 'error', text: apiErrorMessage(reason), role: 'alert' });
      }
    } finally {
      setBusy(false);
    }
  };

  if (session?.authenticated && !changeMode) {
    return (
      <AuthContext.Provider value={{
        username: session.username ?? '',
        logout: () => setPendingAction('logout'),
        change: () => setPendingAction('change'),
      }}>
        {authAlert ? (
          <div role="alert" className="auth-alert">
            <span>{authAlert}</span>
            <button type="button" className="auth-alert-dismiss" onClick={() => setAuthAlert('')}>
              关闭
            </button>
          </div>
        ) : null}
        {children}
        <ConfirmModal
          open={pendingAction === 'logout'}
          title="确认退出登录"
          description="确认退出当前管理员会话？请先保存未提交的配置或编辑。OPC 客户端连接不受网页退出影响。"
          confirmLabel={logoutBusy ? '正在退出…' : '确认退出'}
          cancelLabel="取消"
          tone="warning"
          busy={logoutBusy}
          onConfirm={() => void performLogout()}
          onCancel={() => setPendingAction(null)}
        />
        <ConfirmModal
          open={pendingAction === 'change'}
          title="确认进入修改密码"
          description="进入修改密码页面会离开当前管理视图，请先保存未提交的编辑。密码修改成功后所有网页会话需重新登录。"
          confirmLabel="继续修改密码"
          cancelLabel="取消"
          tone="warning"
          onConfirm={() => {
            setPendingAction(null);
            setPassword('');
            setNewPassword('');
            setConfirm('');
            setAuthAlert('');
            setFeedback(null);
            setFieldError(null);
            setCapsLock(false);
            resetVisibility();
            setChanging(true);
          }}
          onCancel={() => setPendingAction(null)}
        />
      </AuthContext.Provider>
    );
  }

  const eyebrowCode = !session
    ? 'AUTH //'
    : forcedChange
      ? 'SECURITY GATE //'
      : changeMode
        ? 'SECURITY //'
        : 'AUTH //';
  const eyebrowText = !session
    ? '会话状态校验'
    : forcedChange
      ? '强制密码更新'
      : changeMode
        ? '修改管理员密码'
        : '管理员身份验证';
  const consoleTitle = !session
    ? '正在连接管理控制台'
    : forcedChange
      ? '必须修改管理员密码'
      : changeMode
        ? '修改管理员密码'
        : '管理员登录';

  return (
    <main className="login-page">
      <section className="login-stage" aria-label="系统概览与免登录只读入口">
        <div className="login-stage-inner">
          <header className="login-stage-brand">
            <span className="login-brand-mark" aria-hidden="true">
              <RcdBrandMark className="login-brand-svg" size={24} strokeWidth={1.5} />
            </span>
            <div className="login-stage-brand-copy">
              <h1 className="login-stage-title">RCD OPC 管理中心</h1>
              <p className="login-stage-eyebrow">OPC-UA REDUNDANCY HUB</p>
            </div>
          </header>

          <div className="login-stage-body">
            <div className="login-topology-card">
              <span className="login-corner login-corner-tl" aria-hidden="true" />
              <span className="login-corner login-corner-tr" aria-hidden="true" />
              <span className="login-corner login-corner-bl" aria-hidden="true" />
              <span className="login-corner login-corner-br" aria-hidden="true" />
              <div className="login-topology-head">
                <span className="login-topology-eyebrow">
                  <span className="login-topology-eyebrow-code">ARCHITECTURE //</span>
                  <span className="login-topology-eyebrow-label">架构示意</span>
                </span>
                <span className="login-topology-legend" aria-hidden="true">
                  <span className="login-topology-legend-item">
                    <span className="login-legend-line" />
                    主路径
                  </span>
                  <span className="login-topology-legend-item">
                    <span className="login-legend-line login-legend-line-standby" />
                    冗余路径
                  </span>
                </span>
              </div>
              <ArchitectureTopologySvg />
            </div>

            <ul className="login-stage-specs" aria-label="核心能力">
              <li className="login-spec-item">
                <span className="login-spec-index">01</span>
                <span className="login-spec-label">多源采集</span>
              </li>
              <li className="login-spec-item">
                <span className="login-spec-index">02</span>
                <span className="login-spec-label">会话选源</span>
              </li>
              <li className="login-spec-item">
                <span className="login-spec-index">03</span>
                <span className="login-spec-label">中央计算</span>
              </li>
            </ul>
          </div>

          <a href="#/flow" className="login-flow-card">
            <span className="login-flow-copy">
              <span className="login-flow-meta">
                <span className="login-flow-eyebrow">PUBLIC READ-ONLY</span>
                <span className="login-flow-dot" aria-hidden="true" />
                <span className="login-flow-readonly">免登录只读</span>
              </span>
              <span className="login-flow-title">实时数据流监视大屏</span>
              <span className="login-flow-desc">免管理员认证直接查看多源采集、会话路由与计算状态</span>
            </span>
            <span className="login-flow-arrow" aria-hidden="true">
              <ArrowUpRight size={18} />
            </span>
          </a>
        </div>
      </section>

      <section className={`login-console${forcedChange ? ' is-forced-change' : ''}`} aria-label="管理员认证控制台">
        <div className="login-console-inner">
          <header className="login-console-head">
            <div className="login-console-eyebrow">
              <span className="login-console-eyebrow-code">{eyebrowCode}</span>
              <span className="login-console-eyebrow-text">{eyebrowText}</span>
            </div>
            <h2 className="login-console-title">{consoleTitle}</h2>
            {!session ? (
              <p className="login-console-guidance">
                {checkError ? '管理服务会话接口暂时不可达。' : '正在核验当前浏览器会话状态，请稍候。'}
              </p>
            ) : forcedChange ? (
              <div className="login-forced-banner">
                <ShieldAlert aria-hidden="true" size={16} />
                <span>检测到初始密码或弱密码，必须修改后方可进入管理中心。</span>
              </div>
            ) : (
              <p className="login-console-guidance">
                {changeMode
                  ? '修改成功后，所有已登录的网页会话均需重新登录。'
                  : '请使用管理员账号进入设备配置与冗余路由管理。'}
              </p>
            )}
          </header>

          {!session ? (
            <div className="login-checking">
              {checkError ? (
                <>
                  <InlineNotice tone="error">
                    <p role="alert">{checkError}</p>
                  </InlineNotice>
                  <p className="login-checking-hint">请确认管理服务已启动且网络连通后重试；免登录数据流监视入口位于左侧。</p>
                  <button
                    type="button"
                    className="button button-primary button-block"
                    disabled={checking}
                    onClick={() => void check()}
                  >
                    {checking ? '正在重试…' : '重试'}
                  </button>
                </>
              ) : (
                <>
                  <p role="status" className="login-checking-status">正在检查登录状态…</p>
                  <div className="login-skeleton-stack" aria-hidden="true">
                    <div className="login-skeleton-group">
                      <div className="login-skeleton-bar login-skeleton-bar-short" />
                      <div className="login-skeleton-bar" />
                    </div>
                    <div className="login-skeleton-group">
                      <div className="login-skeleton-bar login-skeleton-bar-short" />
                      <div className="login-skeleton-bar" />
                    </div>
                    <div className="login-skeleton-bar login-skeleton-bar-btn" />
                  </div>
                </>
              )}
            </div>
          ) : (
            <form className="login-form" onSubmit={(event) => void submit(event)}>
              {!changeMode ? (
                <div className="login-field">
                  <div className="login-field-head">
                    <label className="login-field-label" htmlFor="auth-username">账号</label>
                  </div>
                  <input
                    id="auth-username"
                    ref={usernameRef}
                    className={`login-input${fieldError === 'credentials' ? ' is-invalid' : ''}`}
                    autoComplete="username"
                    required
                    maxLength={64}
                    value={username}
                    disabled={busy}
                    onChange={(e) => {
                      setUsername(e.target.value);
                      if (fieldError === 'credentials') setFieldError(null);
                    }}
                  />
                </div>
              ) : null}

              <div className="login-field">
                <div className="login-field-head">
                  <label className="login-field-label" htmlFor="auth-password">
                    {changeMode ? '原密码' : '密码'}
                  </label>
                  {capsLock ? (
                    <span className="login-capslock" role="status">大写锁定已开启</span>
                  ) : null}
                </div>
                <div className="login-input-wrap">
                  <input
                    id="auth-password"
                    ref={passwordRef}
                    className={`login-input login-input-password${fieldError === 'credentials' || fieldError === 'current' ? ' is-invalid' : ''}`}
                    type={showPassword ? 'text' : 'password'}
                    autoComplete="current-password"
                    required
                    value={password}
                    disabled={busy || logoutBusy}
                    onChange={(e) => {
                      setPassword(e.target.value);
                      if (fieldError === 'credentials' || fieldError === 'current') setFieldError(null);
                    }}
                    onKeyDown={handlePasswordKeyEvent}
                    onKeyUp={handlePasswordKeyEvent}
                  />
                  <button
                    type="button"
                    className="login-visibility-toggle"
                    aria-label={showPassword ? '隐藏密码' : '显示密码'}
                    aria-pressed={showPassword}
                    disabled={busy || logoutBusy}
                    onClick={() => setShowPassword((prev) => !prev)}
                  >
                    {showPassword ? <EyeOff aria-hidden="true" size={16} /> : <Eye aria-hidden="true" size={16} />}
                  </button>
                </div>
              </div>

              {changeMode ? (
                <>
                  <div className="login-field">
                    <div className="login-field-head">
                      <label className="login-field-label" htmlFor="auth-new-password">新密码</label>
                    </div>
                    <div className="login-input-wrap">
                      <input
                        id="auth-new-password"
                        ref={newPasswordRef}
                        className={`login-input login-input-password${fieldError === 'new-password' ? ' is-invalid' : ''}`}
                        type={showNewPassword ? 'text' : 'password'}
                        autoComplete="new-password"
                        required
                        value={newPassword}
                        disabled={busy || logoutBusy}
                        onChange={(e) => {
                          setNewPassword(e.target.value);
                          if (fieldError === 'new-password') setFieldError(null);
                        }}
                        onKeyDown={handlePasswordKeyEvent}
                        onKeyUp={handlePasswordKeyEvent}
                      />
                      <button
                        type="button"
                        className="login-visibility-toggle"
                        aria-label={showNewPassword ? '隐藏新密码' : '显示新密码'}
                        aria-pressed={showNewPassword}
                        disabled={busy || logoutBusy}
                        onClick={() => setShowNewPassword((prev) => !prev)}
                      >
                        {showNewPassword ? <EyeOff aria-hidden="true" size={16} /> : <Eye aria-hidden="true" size={16} />}
                      </button>
                    </div>
                  </div>

                  <ul className="login-rule-chips" aria-label="密码强度规则">
                    <RuleChip state={lengthRuleState} label={`UTF-8 8–128 字节 (${newPasswordBytes})`} />
                    <RuleChip state={diffRuleState} label="与原密码不同" />
                    <RuleChip state={confirmRuleState} label="两次输入一致" />
                  </ul>

                  <div className="login-field">
                    <div className="login-field-head">
                      <label className="login-field-label" htmlFor="auth-confirm-password">确认新密码</label>
                    </div>
                    <div className="login-input-wrap">
                      <input
                        id="auth-confirm-password"
                        ref={confirmRef}
                        className={`login-input login-input-password${fieldError === 'confirm' ? ' is-invalid' : ''}`}
                        type={showConfirmPassword ? 'text' : 'password'}
                        autoComplete="new-password"
                        required
                        value={confirm}
                        disabled={busy || logoutBusy}
                        onChange={(e) => {
                          setConfirm(e.target.value);
                          if (fieldError === 'confirm') setFieldError(null);
                        }}
                        onKeyDown={handlePasswordKeyEvent}
                        onKeyUp={handlePasswordKeyEvent}
                      />
                      <button
                        type="button"
                        className="login-visibility-toggle"
                        aria-label={showConfirmPassword ? '隐藏确认密码' : '显示确认密码'}
                        aria-pressed={showConfirmPassword}
                        disabled={busy || logoutBusy}
                        onClick={() => setShowConfirmPassword((prev) => !prev)}
                      >
                        {showConfirmPassword ? <EyeOff aria-hidden="true" size={16} /> : <Eye aria-hidden="true" size={16} />}
                      </button>
                    </div>
                  </div>
                </>
              ) : null}

              {feedback ? (
                <InlineNotice tone={feedback.tone}>
                  <p role={feedback.role}>{feedback.text}</p>
                </InlineNotice>
              ) : null}

              <div className={`login-form-actions${changeMode ? ' is-split' : ''}`}>
                <button
                  className="button button-primary button-block"
                  type="submit"
                  disabled={busy || logoutBusy}
                >
                  {busy ? '正在提交…' : changeMode ? '保存密码' : '登录'}
                </button>
                {forcedChange ? (
                  <button
                    className="button button-secondary button-block"
                    type="button"
                    disabled={busy || logoutBusy}
                    onClick={() => void performLogout()}
                  >
                    {logoutBusy ? '正在退出…' : '退出登录'}
                  </button>
                ) : changing ? (
                  <button
                    className="button button-secondary button-block"
                    type="button"
                    disabled={busy || logoutBusy}
                    onClick={() => {
                      setChanging(false);
                      setPassword('');
                      setNewPassword('');
                      setConfirm('');
                      setFeedback(null);
                      setFieldError(null);
                      setCapsLock(false);
                      resetVisibility();
                    }}
                  >
                    取消
                  </button>
                ) : null}
              </div>
            </form>
          )}

          <aside className="login-boundary-card" aria-label="业务边界说明">
            <Info className="login-boundary-icon" aria-hidden="true" size={16} />
            <div className="login-boundary-copy">
              <strong className="login-boundary-title">OPC UA 独立运行</strong>
              <p className="login-boundary-text">网页登录仅控制管理配置端，不影响现场采集与上级订阅。</p>
            </div>
          </aside>
        </div>
      </section>
    </main>
  );
}
