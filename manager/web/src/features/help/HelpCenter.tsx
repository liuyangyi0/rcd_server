import { useEffect, useRef } from 'react';
import { Link, useLocation, useSearchParams } from 'react-router-dom';
import { ArrowLeft, ArrowRight, BookOpen, CheckCircle2, MapPin, Printer, Search, X } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader';
import { CopyTextButton } from '../../components/CopyTextButton';
import { hasAnyOverlay } from '../../components/overlayStack';
import { helpCategories, helpTopics, searchHelp, type HelpSection, type HelpTopic } from './content';
import { helpTasks } from './manual';
import { RelationshipDiagram } from './RelationshipDiagram';
import { helpScreenshots } from './screenshots';
import '../../pages/HelpPage.css';

const entries: Record<string, string> = {
  relationships: '先阅读软件分工，再按任务进入对应页面',
  connect: 'OPC 客户端连接管理端4840；Web中可用点位浏览核对',
  selection: '分组与选源；OPC客户端在原Session内读写或Call',
  commands: 'OPC客户端写入命令；Web“命令记录”核对过程',
  configuration: '下级来源 → 固定来源 → 运维 → 配置 / 进程',
  calculations: '计算中心 → 规则配置 / 状态输入 / 实时结果',
  communication: '客户端连接管理端，选择通信组和物理通信来源',
  'versions-logs': '设备版本、下级日志、系统维护（版本与集群）与命令记录',
  platform: 'Semaphore运维平台 → 设备与版本 / 软件包 / 操作任务',
  troubleshooting: '先固定目标和时间，再按现象查原操作',
};

function helpPath(id: string, index?: number): string {
  const value = new URLSearchParams({ topic: id });
  if (index !== undefined) value.set('section', String(index));
  return `/help?${value}`;
}

function helpAddress(id: string, index?: number): string {
  const url = new URL(window.location.href);
  url.hash = helpPath(id, index);
  return url.href;
}

function focusSection(index: number) {
  const heading = document.getElementById(`help-section-${index}`);
  heading?.scrollIntoView?.({ behavior: 'auto', block: 'start' });
  heading?.focus({ preventScroll: true });
}

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
  if (target.isContentEditable) return true;
  return Boolean(target.closest('[contenteditable="true"], [contenteditable=""]'));
}

function nodeAccessTone(access: string): 'pill-warning' | 'pill-blue' | 'pill-neutral' {
  if (access.includes('写入命令') || access.includes('全局读写')) return 'pill-warning';
  if (access.includes('读写') || access.includes('写入')) return 'pill-blue';
  return 'pill-neutral';
}

function isAsciiType(type: string): boolean {
  return /^[\x20-\x7E]+$/.test(type);
}

export default function HelpCenter() {
  const [params, setParams] = useSearchParams();
  const location = useLocation();
  const query = params.get('q') ?? '';
  const category = params.get('category') ?? '';
  const topicId = params.get('topic') ?? 'getting-started';
  const topic = helpTopics.find((item) => item.id === topicId);
  const results = searchHelp(query, category);
  const filtering = Boolean(query.trim() || category);
  const title = useRef<HTMLHeadingElement>(null);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const focusArticle = useRef(false);
  const rawSection = params.get('section');
  const requested = rawSection === null ? undefined : Number(rawSection);
  const sectionIndex = topic && requested !== undefined && rawSection !== null && /^\d+$/.test(rawSection)
    && Number.isSafeInteger(requested) && requested < topic.sections.length ? requested : undefined;
  const invalidSection = rawSection !== null && sectionIndex === undefined;
  const topicIndex = helpTopics.findIndex((item) => item.id === topicId);

  useEffect(() => {
    document.body.classList.add('is-help-page');
    return () => {
      document.body.classList.remove('is-help-page');
    };
  }, []);

  useEffect(() => {
    if (filtering) return;
    if (sectionIndex !== undefined) focusSection(sectionIndex);
    else if (focusArticle.current && title.current) {
      title.current.scrollIntoView?.({ behavior: 'auto', block: 'start' });
      title.current.focus({ preventScroll: true });
    }
    focusArticle.current = false;
  }, [location.key, topicId, sectionIndex, filtering]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey) return;
      if (event.defaultPrevented || hasAnyOverlay()) return;
      if (isEditableElement(event.target) || isEditableElement(document.activeElement)) return;
      const input = searchInputRef.current;
      if (!input || input.disabled || input.closest('[hidden], [inert], [aria-hidden="true"]')) return;
      event.preventDefault();
      input.focus();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

  function filter(key: string, value: string) {
    const next = new URLSearchParams(params);
    if (value) next.set(key, value); else next.delete(key);
    next.delete('section');
    setParams(next, { replace: true });
  }

  const navigateArticle = () => { focusArticle.current = true; };
  const goToSection = (index: number) => {
    setParams({ topic: topicId, section: String(index) });
    focusSection(index);
  };

  return (
    <div className="page help-page">
      <PageHeader
        title="帮助中心"
        code="MANUAL"
        description="按任务查找操作步骤、参数、OPC节点和故障处理。说明更新：2026-10-27。"
        actions={
          <div className="help-header-actions">
            <Link className="button button-outline button-small" to="/help" onClick={navigateArticle}>
              <BookOpen aria-hidden="true" size={14} />快速上手
            </Link>
            <button
              className="button button-outline button-small"
              type="button"
              disabled={filtering || !topic}
              onClick={() => window.print()}
            >
              <Printer aria-hidden="true" size={14} />打印本篇
            </button>
          </div>
        }
      />
      <div className="help-toolbar" role="search" aria-label="搜索帮助">
        <div className="help-search">
          <Search size={15} aria-hidden="true" />
          <label className="help-sr-only" htmlFor="help-search-input">搜索说明、节点或参数</label>
          <input
            id="help-search-input"
            ref={searchInputRef}
            type="search"
            value={query}
            placeholder="例如：发送间隔、状态输入、首次安装、BadNoCommunication（按 / 快捷聚焦）"
            onChange={(event) => filter('q', event.target.value)}
            onKeyDown={(event) => {
              if (event.key === 'Escape' && query) {
                event.preventDefault();
                filter('q', '');
              }
            }}
          />
          {query ? (
            <button
              type="button"
              className="help-search-clear"
              aria-label="清空搜索词"
              title="清空搜索词"
              onClick={() => { filter('q', ''); searchInputRef.current?.focus(); }}
            >
              <X size={14} aria-hidden="true" />
            </button>
          ) : (
            <kbd className="help-search-kbd" aria-hidden="true">/</kbd>
          )}
        </div>
        <label className="help-category">
          <span>主题分类</span>
          <select value={category} onChange={(event) => filter('category', event.target.value)}>
            <option value="">全部分类</option>
            {helpCategories.map((item) => <option key={item}>{item}</option>)}
          </select>
        </label>
        {filtering ? (
          <button
            className="button button-outline button-small"
            type="button"
            onClick={() => setParams({ topic: topic?.id ?? 'getting-started' })}
          >
            清除筛选
          </button>
        ) : null}
      </div>
      <label className="help-mobile-topic">
        阅读主题
        <select value={topic?.id ?? ''} onChange={(event) => { navigateArticle(); setParams({ topic: event.target.value }); }}>
          {!topic ? <option value="" disabled>请选择帮助主题</option> : null}
          {helpCategories.map((item) => (
            <optgroup key={item} label={item}>
              {helpTopics.filter((entry) => entry.category === item).map((entry) => (
                <option key={entry.id} value={entry.id}>{entry.title}</option>
              ))}
            </optgroup>
          ))}
        </select>
      </label>
      <div className="help-layout">
        <nav className="help-topics" aria-label="帮助主题">
          <span className="help-topics-label">
            <BookOpen size={15} aria-hidden="true" />使用指南 <small>{helpTopics.length}篇</small>
          </span>
          {helpCategories.map((item) => (
            <div key={item}>
              <h2>{item}</h2>
              {helpTopics.filter((entry) => entry.category === item).map((entry) => (
                <Link
                  key={entry.id}
                  to={helpPath(entry.id)}
                  aria-current={!filtering && topic?.id === entry.id ? 'page' : undefined}
                  onClick={navigateArticle}
                >
                  {entry.title}
                </Link>
              ))}
            </div>
          ))}
        </nav>
        <div className="help-content">
          {filtering ? (
            <section className="help-results" aria-labelledby="help-results-title">
              <h2 id="help-results-title">找到 {results.length} 个主题</h2>
              <p role="status">
                {results.length
                  ? '可直接打开匹配章节，不必从长篇说明开头查找。'
                  : '没有匹配内容。试试“来源ID”“发送间隔”“状态值5”等关键词，或清除分类。'}
              </p>
              {results.map(({ topic: entry, sections }) => (
                <div className="help-search-result" key={entry.id}>
                  <Link className="help-result" to={helpPath(entry.id)} onClick={navigateArticle}>
                    <small>{entry.category}</small>
                    <strong>{entry.title}<ArrowRight size={16} aria-hidden="true" /></strong>
                    <span>{entry.summary}</span>
                  </Link>
                  {sections.length ? (
                    <ul className="help-search-sections">
                      {sections.map((section) => (
                        <li key={section.index}>
                          <Link to={helpPath(entry.id, section.index)} onClick={navigateArticle}>
                            <strong>{section.title}</strong>
                            <span>{section.excerpt}</span>
                          </Link>
                        </li>
                      ))}
                    </ul>
                  ) : null}
                </div>
              ))}
            </section>
          ) : topic ? (
            <div className="help-reading-grid">
              <nav className="help-toc" aria-label="本篇目录">
                <strong>本篇内容</strong>
                {topic.sections.map((section, index) => (
                  <button
                    type="button"
                    key={section.title}
                    aria-current={sectionIndex === index ? 'location' : undefined}
                    onClick={() => goToSection(index)}
                  >
                    <span aria-hidden="true">{String(index + 1).padStart(2, '0')}</span>
                    {section.title}
                  </button>
                ))}
              </nav>
              <article className="help-article" aria-labelledby="help-article-title" key={topic.id}>
                <header>
                  <div className="help-article-meta">
                    <small>{topic.category}</small>
                    <CopyTextButton value={helpAddress(topic.id)} label="复制本篇链接" />
                  </div>
                  <h2 id="help-article-title" tabIndex={-1} ref={title}>{topic.title}</h2>
                  <p>{topic.summary}</p>
                </header>
                {invalidSection ? (
                  <p role="status" className="help-link-notice">章节链接不存在，已保留本篇全文；请从本篇目录重新选择。</p>
                ) : null}
                {(topic.entry || entries[topic.id]) ? (
                  <div className="help-entry">
                    <MapPin size={17} aria-hidden="true" />
                    <div>
                      <strong>从哪里进入</strong>
                      <p>{topic.entry ?? entries[topic.id]}</p>
                      {topic.audience ? <small>适用：{topic.audience}</small> : null}
                    </div>
                  </div>
                ) : null}
                {topic.prerequisites?.length ? (
                  <aside className="help-prerequisites">
                    <strong>操作前准备</strong>
                    <ul>{topic.prerequisites.map((item) => <li key={item}>{item}</li>)}</ul>
                  </aside>
                ) : null}
                {topic.id === 'getting-started' ? (
                  <nav className="help-task-grid" aria-label="常用任务">
                    {helpTasks.map((task) => (
                      <Link to={helpPath(task.topic)} key={task.topic} onClick={navigateArticle}>
                        <strong>{task.title}<ArrowRight size={16} aria-hidden="true" /></strong>
                        <span>{task.description}</span>
                      </Link>
                    ))}
                  </nav>
                ) : null}
                {topic.id === 'relationships' ? <RelationshipDiagram /> : null}
                {topic.sections.map((section, index) => (
                  <HelpSectionView key={section.title} section={section} index={index} topicId={topic.id} />
                ))}
                <RelatedLinks topic={topic} onNavigate={navigateArticle} />
                <nav className="help-article-pager" aria-label="前后篇">
                  {topicIndex > 0 ? (
                    <Link to={helpPath(helpTopics[topicIndex - 1].id)} onClick={navigateArticle}>
                      <ArrowLeft size={16} />上一篇：{helpTopics[topicIndex - 1].title}
                    </Link>
                  ) : <span />}
                  {topicIndex + 1 < helpTopics.length ? (
                    <Link to={helpPath(helpTopics[topicIndex + 1].id)} onClick={navigateArticle}>
                      下一篇：{helpTopics[topicIndex + 1].title}<ArrowRight size={16} />
                    </Link>
                  ) : null}
                </nav>
                <footer className="help-readonly">
                  本页只提供说明与复制，不执行设备命令、不修改配置、不启停服务。示例中的占位符及现场数据须自行替换；截图带采集日期，不能当成当前状态。
                </footer>
              </article>
            </div>
          ) : (
            <section className="help-missing">
              <h2>未找到这个帮助主题</h2>
              <p>链接可能已失效，其他功能不受影响。</p>
              <Link className="button button-outline button-small" to="/help">返回快速上手</Link>
            </section>
          )}
        </div>
      </div>
    </div>
  );
}

function HelpSectionView({ section, index, topicId }: { section: HelpSection; index: number; topicId: string }) {
  const denseNodes = (section.nodes?.length ?? 0) >= 10;
  return (
    <section className="help-section" aria-labelledby={`help-section-${index}`}>
      <div className="help-section-heading">
        <div className="help-section-title">
          <span className="help-section-idx" aria-hidden="true">{String(index + 1).padStart(2, '0')}</span>
          <h3 id={`help-section-${index}`} tabIndex={-1}>{section.title}</h3>
        </div>
        <CopyTextButton value={helpAddress(topicId, index)} label={`复制${section.title}链接`} />
      </div>
      {section.paragraphs?.map((text) => <p key={text}>{text}</p>)}
      {section.steps ? <ol className="help-steps">{section.steps.map((text) => <li key={text}>{text}</li>)}</ol> : null}
      {(helpScreenshots[`${topicId}:${index}`] ?? []).map((shot) => (
        <figure className="help-screenshot" key={shot.id}>
          <figcaption>
            <strong>{shot.caption}</strong>
            <span className="pill-badge pill-warning">
              当时快照 · {new Date(shot.capturedAt).toLocaleDateString('zh-CN', { timeZone: 'Asia/Shanghai' })} · 非实时
            </span>
          </figcaption>
          <div className="help-screenshot-frame">
            <a href={`${import.meta.env.BASE_URL}help/screenshots/${shot.id}.jpg`} target="_blank" rel="noreferrer" aria-label={`查看原图：${shot.caption}`}>
              <img src={`${import.meta.env.BASE_URL}help/screenshots/${shot.id}.jpg`} alt={shot.caption} width={1440} height={960} loading="lazy" />
            </a>
          </div>
          <ol>{shot.points.map((point) => <li key={point}>{point}</li>)}</ol>
          <a className="help-image-link" href={`${import.meta.env.BASE_URL}help/screenshots/${shot.id}.jpg`} target="_blank" rel="noreferrer">查看原图（新标签页）</a>
        </figure>
      ))}
      {section.caution ? <aside className="help-caution"><strong>注意</strong><p>{section.caution}</p></aside> : null}
      {section.nodes ? (
        <div className={`help-nodes${denseNodes ? ' help-nodes-dense' : ''}`}>
          {section.nodes.map((node) => (
            <div className="help-node" key={node.name}>
              <div>
                <code>{node.name}</code>
                <CopyTextButton value={node.name} label="复制节点" />
              </div>
              <div className="help-node-meta">
                <span className={`pill-badge pill-neutral${isAsciiType(node.type) ? ' mono' : ''}`}>{node.type}</span>
                <span className={`pill-badge ${nodeAccessTone(node.access)}`}>{node.access}</span>
              </div>
              <p>{node.description}</p>
            </div>
          ))}
        </div>
      ) : null}
      {section.table ? (
        <div className="help-table-scroll" role="region" aria-label={`${section.title}表格`} tabIndex={0}>
          <table className="help-table">
            <thead>
              <tr>{section.table.headings.map((heading) => <th key={heading} scope="col">{heading}</th>)}</tr>
            </thead>
            <tbody>
              {section.table.rows.map((row, rowIndex) => (
                <tr key={rowIndex}>{row.map((cell, col) => <td key={col}>{cell}</td>)}</tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {section.examples?.map((example) => (
        <div className="help-example" key={example.title}>
          <div className="help-example-header">
            <h4>{example.title}</h4>
            <CopyTextButton value={example.text} label={`复制${example.title}`} />
          </div>
          {example.note ? <p>{example.note}</p> : null}
          <pre tabIndex={0} aria-label={example.title}><code>{example.text}</code></pre>
        </div>
      ))}
      {section.checks?.length ? (
        <div className="help-checks">
          <strong><CheckCircle2 size={17} aria-hidden="true" />完成后检查</strong>
          <ul>{section.checks.map((item) => <li key={item}>{item}</li>)}</ul>
        </div>
      ) : null}
    </section>
  );
}

function RelatedLinks({ topic, onNavigate }: { topic: HelpTopic; onNavigate: () => void }) {
  const related = topic.related?.flatMap((id) => {
    const entry = helpTopics.find((item) => item.id === id);
    return entry ? [entry] : [];
  }) ?? [];
  return (
    <>
      {related.length ? (
        <nav className="help-related-guides" aria-label="相关说明">
          <strong>相关说明</strong>
          {related.map((entry) => (
            <Link key={entry.id} to={helpPath(entry.id)} onClick={onNavigate}>
              {entry.title}<ArrowRight size={14} aria-hidden="true" />
            </Link>
          ))}
        </nav>
      ) : null}
      <nav className="help-related" aria-label="前往操作页面">
        <strong>去哪里操作</strong>
        {topic.links.map((link) => (
          <Link className="button button-outline button-small help-action-pill" key={link.to} to={link.to}>
            {link.label}<ArrowRight size={14} aria-hidden="true" />
          </Link>
        ))}
      </nav>
    </>
  );
}
