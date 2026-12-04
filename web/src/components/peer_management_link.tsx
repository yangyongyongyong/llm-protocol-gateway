import React from 'react';

/**
 * 管理页公网地址链接。空值不渲染任何占位；历史数据里的非 http(s) 值只显示
 * 文本，不交给浏览器当可执行链接处理。
 */
export function PeerManagementLink({
  url,
  className = 'peer-management-url',
}: {
  url?: string;
  className?: string;
}) {
  const value = url?.trim();
  if (!value) return null;
  let safe = false;
  try {
    const parsed = new URL(value);
    safe = parsed.protocol === 'http:' || parsed.protocol === 'https:';
  } catch {
    safe = false;
  }
  if (!safe) return <span className={className} title={value}>{value}</span>;
  return (
    <a
      className={className}
      href={value}
      target="_blank"
      rel="noreferrer"
      title={value}
    >
      {value}
    </a>
  );
}
