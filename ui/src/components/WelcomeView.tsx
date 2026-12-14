import type { UIConfig, WelcomeCard } from "../api";
import {
  ActivityIcon,
  ArrowRightIcon,
  CpuIcon,
  DatabaseIcon,
  FolderIcon,
  ImageIcon,
  SearchIcon,
  ShieldIcon,
  SparklesIcon,
  TerminalIcon,
} from "./Icons";
import { Markdown } from "./Markdown";

interface WelcomeViewProps {
  uiConfig: UIConfig;
  layoutOverride?: "console" | "centered" | "compact" | null;
  isNarrow?: boolean;
  onSendPrompt: (prompt: string) => void;
  onRunCommand: (cmd: string) => void;
}

function renderCardIcon(icon?: string) {
  switch ((icon || "").toLowerCase()) {
    case "activity":
      return <ActivityIcon size={15} />;
    case "folder":
      return <FolderIcon size={15} />;
    case "terminal":
      return <TerminalIcon size={15} />;
    case "shield":
      return <ShieldIcon size={15} />;
    case "search":
      return <SearchIcon size={15} />;
    case "database":
      return <DatabaseIcon size={15} />;
    case "image":
      return <ImageIcon size={15} />;
    case "cpu":
      return <CpuIcon size={15} />;
    default:
      return <SparklesIcon size={15} />;
  }
}

function formatCtxWindow(maxTokens?: number): string {
  if (!maxTokens) return "256k";
  return `${Math.round(maxTokens / 1000)}k`;
}

export function WelcomeView({
  uiConfig,
  layoutOverride,
  isNarrow,
  onSendPrompt,
  onRunCommand,
}: WelcomeViewProps) {
  const wp = uiConfig.welcomePage;
  const rawLayout = layoutOverride || wp?.layout || "console";
  const effectiveLayout = isNarrow ? "compact" : rawLayout;

  const title = wp?.title || uiConfig.title;
  const subtitle = wp?.subtitle || uiConfig.welcome;

  const cards: WelcomeCard[] =
    wp?.cards && wp.cards.length > 0
      ? wp.cards
      : (uiConfig.suggestions ?? []).map((s, idx) => ({
          category: s.startsWith("/") ? "快捷指令" : "常用排查",
          icon: s.startsWith("/") ? "terminal" : idx % 2 === 0 ? "activity" : "folder",
          title: s.length > 44 ? s.slice(0, 44) + "…" : s,
          description: s,
          prompt: s,
        }));

  const toolsCount = uiConfig.tools?.length ?? 0;
  const skillsCount = uiConfig.skills?.length ?? 0;
  const cmdsCount = uiConfig.commands?.length ?? 0;

  return (
    <div className={`ak-welcome ak-welcome-${effectiveLayout}`}>
      <div className="ak-welcome-hero">
        <div className="ak-welcome-brand-row">
          <div className="ak-welcome-logo">
            {wp?.logoUrl ? (
              <img src={wp.logoUrl} alt={title} className="ak-welcome-logo-img" />
            ) : wp?.logoSvg ? (
              <span
                className="ak-welcome-logo-svg"
                dangerouslySetInnerHTML={{ __html: wp.logoSvg }}
              />
            ) : (
              <TerminalIcon size={20} />
            )}
          </div>
          <div className="ak-welcome-headings">
            {wp?.badge && <span className="ak-welcome-badge">{wp.badge}</span>}
            <h2 className="ak-welcome-title">{title}</h2>
          </div>
        </div>

        {subtitle && (
          <div className="ak-welcome-subtitle">
            <Markdown content={subtitle} />
          </div>
        )}

        <div className="ak-welcome-caps">
          {uiConfig.model && (
            <span className="ak-cap-chip">
              <CpuIcon size={12} />
              <span>{uiConfig.model}</span>
            </span>
          )}
          <span className="ak-cap-chip">上下文 {formatCtxWindow(uiConfig.maxContextTokens)}</span>
          <span className="ak-cap-chip">工具 {toolsCount}</span>
          {skillsCount > 0 && <span className="ak-cap-chip">Skills {skillsCount}</span>}
          {cmdsCount > 0 && <span className="ak-cap-chip">指令 {cmdsCount}</span>}
          {uiConfig.supportsVision && <span className="ak-cap-chip ak-cap-ok">视觉多模态</span>}
          {uiConfig.supportsAudio && <span className="ak-cap-chip ak-cap-ok">音频多模态</span>}
          {uiConfig.agentsMDPath && <span className="ak-cap-chip ak-cap-ok">AGENTS.md</span>}
        </div>
      </div>

      {cards.length > 0 && (
        <div className="ak-welcome-grid">
          {cards.map((card, idx) => (
            <button
              key={`${card.title}-${idx}`}
              type="button"
              className="ak-welcome-card"
              onClick={() => {
                if (card.command) {
                  onRunCommand(card.command);
                } else {
                  onSendPrompt(card.prompt || card.title);
                }
              }}
            >
              <div className="ak-welcome-card-top">
                <span className="ak-welcome-card-icon">{renderCardIcon(card.icon)}</span>
                {card.category && <span className="ak-welcome-card-cat">{card.category}</span>}
                <ArrowRightIcon size={13} className="ak-welcome-card-arrow" />
              </div>
              <div className="ak-welcome-card-title">{card.title}</div>
              {card.description && (
                <div className="ak-welcome-card-desc">{card.description}</div>
              )}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
