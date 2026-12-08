export interface SlashCandidate {
  cmd: string;
  argsHint?: string;
  desc: string;
  category: string;
  kind: "command" | "skill";
  commandKind?: string;
}

interface SlashMenuProps {
  items: SlashCandidate[];
  activeIndex: number;
  onHover: (idx: number) => void;
  onSelect: (item: SlashCandidate) => void;
}

export function SlashMenu({ items, activeIndex, onHover, onSelect }: SlashMenuProps) {
  if (items.length === 0) return null;

  return (
    <div className="ak-slash-menu" role="listbox" aria-label="斜杠指令列表">
      <div className="ak-slash-head">
        <span>命令面板 · ↑↓ 选择 · Tab 补全 · Enter 执行 · Esc 关闭</span>
        <span>{items.length} 项</span>
      </div>
      <div className="ak-slash-list">
        {items.map((item, idx) => {
          const active = idx === activeIndex;
          return (
            <button
              key={item.cmd}
              type="button"
              role="option"
              aria-selected={active}
              className={`ak-slash-item ${active ? "is-active" : ""}`}
              onMouseEnter={() => onHover(idx)}
              onClick={() => onSelect(item)}
            >
              <div className="ak-slash-left">
                <code>{item.cmd}</code>
                {item.argsHint && <span className="ak-slash-args">{item.argsHint}</span>}
                <span className="ak-slash-cat">{item.category}</span>
              </div>
              <span className="ak-slash-desc">{item.desc}</span>
            </button>
          );
        })}
      </div>
    </div>
  );
}
