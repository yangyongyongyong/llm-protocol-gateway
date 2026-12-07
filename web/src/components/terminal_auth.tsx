import { useEffect, useRef, type FormEvent } from 'react';

export interface TerminalAuthGateProps {
  authSetupMode: boolean;
  authUsername: string;
  setAuthUsername: (val: string) => void;
  authPassword: string;
  setAuthPassword: (val: string) => void;
  authPasswordConfirm: string;
  setAuthPasswordConfirm: (val: string) => void;
  authBusy: boolean;
  authError: string;
  loginHint: string;
  // 「信任此安全设备」由 App 持有：登录请求要把它带给服务端决定会话 cookie 是否持久。
  trustDevice: boolean;
  setTrustDevice: (val: boolean) => void;
  onSubmit: () => Promise<void> | void;
}

/** 保留终端风格，登录与受信任入口的首次设密共用表单，不共用输入字段。 */
export function TerminalAuthGate({
  authSetupMode,
  authUsername,
  setAuthUsername,
  authPassword,
  setAuthPassword,
  authPasswordConfirm,
  setAuthPasswordConfirm,
  authBusy,
  authError,
  loginHint,
  trustDevice,
  setTrustDevice,
  onSubmit,
}: TerminalAuthGateProps) {

  const usernameRef = useRef<HTMLInputElement>(null);
  const passwordRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (authSetupMode) {
      passwordRef.current?.focus();
    } else if (authUsername && authUsername.trim() !== '') {
      passwordRef.current?.focus();
    } else {
      usernameRef.current?.focus();
    }
  }, [authSetupMode]);

  // Enter 和点击走同一条提交路径，具体端点由外层根据服务端能力选择。
  function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!authBusy) void onSubmit();
  }

  return (
    <div className="auth-terminal-shell">
      <div className="auth-terminal-window">
        {/* macOS window title bar */}
        <div className="auth-terminal-titlebar">
          <div className="auth-terminal-dots">
            <span className="auth-terminal-dot close" />
            <span className="auth-terminal-dot minimize" />
            <span className="auth-terminal-dot maximize" />
          </div>
          <div className="auth-terminal-title">gateway-login — zsh — 80x24</div>
          <div className="auth-terminal-titlebar-spacer" />
        </div>

        {/* Terminal body */}
        <form className="auth-terminal-body" method="post" onSubmit={handleSubmit} aria-describedby="auth-terminal-hint">
          {/* Header with Protocol Gateway Logo + Title */}
          <div className="auth-terminal-header">
            <div className="auth-terminal-logo-wrap">
              <svg className="auth-terminal-logo-icon" viewBox="0 0 40 40" width="38" height="38" fill="none">
                <rect width="40" height="40" rx="10" fill="url(#pg-logo-bg)" />
                <circle cx="20" cy="20" r="9.5" stroke="url(#pg-logo-ring)" strokeWidth="2.8" strokeLinecap="round" />
                <path d="M12 20H15M25 20H28M20 12V15M20 25V28" stroke="#38bdf8" strokeWidth="2" strokeLinecap="round" />
                <circle cx="20" cy="20" r="4" fill="url(#pg-logo-core)" />
                <defs>
                  <linearGradient id="pg-logo-bg" x1="0" y1="0" x2="40" y2="40" gradientUnits="userSpaceOnUse">
                    <stop stopColor="#1e1b4b" />
                    <stop offset="1" stopColor="#0f172a" />
                  </linearGradient>
                  <linearGradient id="pg-logo-ring" x1="10" y1="10" x2="30" y2="30" gradientUnits="userSpaceOnUse">
                    <stop stopColor="#38bdf8" />
                    <stop offset="0.5" stopColor="#6366f1" />
                    <stop offset="1" stopColor="#a855f7" />
                  </linearGradient>
                  <linearGradient id="pg-logo-core" x1="16" y1="16" x2="24" y2="24" gradientUnits="userSpaceOnUse">
                    <stop stopColor="#38bdf8" />
                    <stop offset="1" stopColor="#818cf8" />
                  </linearGradient>
                </defs>
              </svg>
            </div>
            <div className="auth-terminal-brand">
              <div className="auth-terminal-brand-title">协议网关</div>
              <div className="auth-terminal-brand-sub">LLM Protocol Gateway 工作台</div>
            </div>
          </div>

          {/* Terminal Session Logs */}
          <div className="auth-terminal-logs">
            <div className="auth-terminal-line muted">Last login: today on ttys001</div>
            <div className="auth-terminal-line muted">Welcome to LLM Protocol Gateway secure shell.</div>

            {/* Prompt Line 1: Username */}
            {!authSetupMode && (
              <div className="auth-terminal-prompt-line" onClick={() => usernameRef.current?.focus()}>
                <span className="auth-terminal-prompt">gateway %</span>
                <input
                  ref={usernameRef}
                  type="text"
                  name="username"
                  aria-label="账号"
                  autoComplete="username"
                  className="auth-terminal-cmd-input"
                  value={authUsername}
                  onChange={(e) => setAuthUsername(e.target.value)}
                  placeholder="账号（如 admin）"
                  disabled={authBusy}
                  spellCheck={false}
                />
              </div>
            )}

            {/* Prompt Line 2: Password */}
            <div className="auth-terminal-prompt-line" onClick={() => passwordRef.current?.focus()}>
              <span className="auth-terminal-prompt">gateway %</span>
              <input
                ref={passwordRef}
                type="password"
                name="password"
                aria-label={authSetupMode ? '新密码' : '密码'}
                placeholder={authSetupMode ? '设置内置 admin 密码' : '密码'}
                autoComplete={authSetupMode ? 'new-password' : 'current-password'}
                className="auth-terminal-cmd-input password-input"
                value={authPassword}
                onChange={(e) => setAuthPassword(e.target.value)}
                disabled={authBusy}
                spellCheck={false}
              />
            </div>

            {/* Setup Mode: Confirm Password */}
            {authSetupMode && (
              <label className="auth-terminal-prompt-line">
                <span className="auth-terminal-prompt">gateway %</span>
                <input
                  type="password"
                  aria-label="确认密码"
                  autoComplete="new-password"
                  className="auth-terminal-cmd-input password-input"
                  value={authPasswordConfirm}
                  onChange={(e) => setAuthPasswordConfirm(e.target.value)}
                  placeholder="再输一次以确认"
                  disabled={authBusy}
                  spellCheck={false}
                />
              </label>
            )}
          </div>

          {/* Hint Line */}
          <div className="auth-terminal-hint-line" id="auth-terminal-hint">
            {authSetupMode
              ? '为内置 admin 设置并确认密码（至少 8 位）。'
              : loginHint}
          </div>

          {/* Error Message */}
          {authError ? (
            <div className="auth-terminal-line error-line" role="alert">
              [error] {authError}
            </div>
          ) : null}

          {/* Busy State */}
          {authBusy ? (
            <div className="auth-terminal-line busy-line">
              [authenticating...] {authSetupMode ? '正在设置密码，请稍候' : '正在验证身份凭据，请稍候'}
            </div>
          ) : null}

          {/* Checkbox Section */}
          {/* 「信任此安全设备」由 App 随登录请求提交；服务端决定会话 cookie 是否持久。 */}
          {!authSetupMode && <div className="auth-terminal-trust-wrapper">
            <label className="auth-terminal-checkbox-row">
              <input
                type="checkbox"
                className="auth-terminal-checkbox-input"
                checked={trustDevice}
                onChange={(e) => setTrustDevice(e.target.checked)}
              />
              <span className={`auth-terminal-checkbox-box ${trustDevice ? 'checked' : ''}`}>
                {trustDevice && (
                  <svg viewBox="0 0 12 12" width="10" height="10" fill="none">
                    <path
                      d="M2.5 6L4.8 8.5L9.5 3.5"
                      stroke="#ffffff"
                      strokeWidth="1.8"
                      strokeLinecap="round"
                      strokeLinejoin="round"
                    />
                  </svg>
                )}
              </span>
              <span className="auth-terminal-checkbox-label">
                信任此安全设备（30 天内免登录）
              </span>
            </label>
            <div className="auth-terminal-checkbox-sub">
              仅在个人电脑上勾选；主动退出后将取消本设备信任。
            </div>
          </div>}

          {/* Action Buttons Section */}
          <div className="auth-terminal-actions">
            <button
              type="submit"
              className="auth-terminal-btn"
              disabled={authBusy}
            >
              <span>{authSetupMode ? (authBusy ? '设置中…' : '设置密码并进入') : (authBusy ? '登录中…' : '登录')}</span>
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
