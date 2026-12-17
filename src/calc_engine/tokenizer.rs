//! 表达式词法分析器。
//!
//! 将表达式字符串拆分为 Token 流，支持算术、逻辑、位运算、
//! 比较运算符以及数字字面量和变量标识符。

/// 词法单元。
#[derive(Debug, Clone, PartialEq)]
pub enum Token {
    /// 整数字面量。
    Int(i64),
    /// 浮点数字面量。
    Float(f64),
    /// 变量标识符。
    Ident(String),

    // 算术
    Plus,
    Minus,
    Star,
    Slash,
    Percent,

    // 位运算
    Amp,        // & (单独出现时为按位与)
    Pipe,       // | (单独出现时为按位或)
    Caret,      // ^
    Tilde,      // ~
    ShiftLeft,  // <<
    ShiftRight, // >>

    // 逻辑
    And,  // &&
    Or,   // ||
    Bang, // !

    // 比较
    Eq,    // ==
    NotEq, // !=
    Lt,    // <
    Gt,    // >
    LtEq,  // <=
    GtEq,  // >=

    // 分组
    LParen,
    RParen,
    Comma,

    // 结束
    Eof,
}

/// 将表达式字符串解析为 Token 列表。
///
/// # Errors
/// 遇到非法字符或格式错误时返回描述性错误信息。
pub fn tokenize(input: &str) -> Result<Vec<Token>, String> {
    let chars: Vec<char> = input.chars().collect();
    let mut tokens = Vec::new();
    let mut pos = 0;

    while pos < chars.len() {
        let ch = chars[pos];

        // 跳过空白
        if ch.is_ascii_whitespace() {
            pos += 1;
            continue;
        }

        // 数字字面量 或 以数字开头的标识符（如 KKS "9CYE91GH201_SL1"）
        if ch.is_ascii_digit()
            || (ch == '.' && pos + 1 < chars.len() && chars[pos + 1].is_ascii_digit())
        {
            let start = pos;
            // 先尝试消费数字（含至多一个小数点）
            let mut has_dot = false;
            while pos < chars.len() && (chars[pos].is_ascii_digit() || chars[pos] == '.') {
                if chars[pos] == '.' {
                    if has_dot {
                        break;
                    }
                    has_dot = true;
                }
                pos += 1;
            }

            if has_dot {
                // 含小数点的字面量绝不回退为标识符；支持科学计数法 [eE][+-]?[0-9]+
                if pos < chars.len() && matches!(chars[pos], 'e' | 'E') {
                    pos += 1;
                    if pos < chars.len() && matches!(chars[pos], '+' | '-') {
                        pos += 1;
                    }
                    let exp_digits_start = pos;
                    while pos < chars.len() && chars[pos].is_ascii_digit() {
                        pos += 1;
                    }
                    if pos == exp_digits_start {
                        let raw: String = chars[start..pos].iter().collect();
                        return Err(format!("浮点数字面量 '{}' 缺少指数数字", raw));
                    }
                }
                if pos < chars.len()
                    && (chars[pos].is_ascii_alphabetic() || chars[pos] == '_' || chars[pos] == '.')
                {
                    let raw: String = chars[start..=pos].iter().collect();
                    return Err(format!("非法浮点数字面量 '{}'", raw));
                }
                let num_str: String = chars[start..pos].iter().collect();
                let num = num_str
                    .parse::<f64>()
                    .map_err(|e| format!("无法解析浮点数 '{}': {}", num_str, e))?;
                if !num.is_finite() {
                    return Err(format!("浮点数字面量 '{}' 超出有限值范围", num_str));
                }
                tokens.push(Token::Float(num));
            } else if pos + 2 < chars.len()
                && matches!(chars[pos], 'e' | 'E')
                && matches!(chars[pos + 1], '+' | '-')
                && chars[pos + 2].is_ascii_digit()
            {
                // 整数后接显式正负号指数的科学计数法（如 1e-3、1E+3），同时保留 1E01 类 KKS 标识符
                pos += 2;
                while pos < chars.len() && chars[pos].is_ascii_digit() {
                    pos += 1;
                }
                if pos < chars.len()
                    && (chars[pos].is_ascii_alphabetic() || chars[pos] == '_' || chars[pos] == '.')
                {
                    let raw: String = chars[start..=pos].iter().collect();
                    return Err(format!("非法科学计数法浮点数字面量 '{}'", raw));
                }
                let num_str: String = chars[start..pos].iter().collect();
                let num = num_str
                    .parse::<f64>()
                    .map_err(|e| format!("无法解析浮点数 '{}': {}", num_str, e))?;
                if !num.is_finite() {
                    return Err(format!("浮点数字面量 '{}' 超出有限值范围", num_str));
                }
                tokens.push(Token::Float(num));
            } else if pos < chars.len() && (chars[pos].is_ascii_alphabetic() || chars[pos] == '_') {
                // 如果纯数字后面紧跟字母或下划线，说明这是以数字开头的标识符
                while pos < chars.len() && (chars[pos].is_ascii_alphanumeric() || chars[pos] == '_')
                {
                    pos += 1;
                }
                let ident: String = chars[start..pos].iter().collect();
                tokens.push(Token::Ident(ident));
            } else {
                let num_str: String = chars[start..pos].iter().collect();
                let num = num_str
                    .parse::<i64>()
                    .map_err(|e| format!("无法解析整数 '{}': {}", num_str, e))?;
                tokens.push(Token::Int(num));
            }
            continue;
        }

        // 标识符
        if ch.is_ascii_alphabetic() || ch == '_' {
            let start = pos;
            while pos < chars.len() && (chars[pos].is_ascii_alphanumeric() || chars[pos] == '_') {
                pos += 1;
            }
            let ident: String = chars[start..pos].iter().collect();
            tokens.push(Token::Ident(ident));
            continue;
        }

        // 运算符与标点
        match ch {
            '+' => {
                tokens.push(Token::Plus);
                pos += 1;
            }
            '-' => {
                tokens.push(Token::Minus);
                pos += 1;
            }
            '*' => {
                tokens.push(Token::Star);
                pos += 1;
            }
            '/' => {
                tokens.push(Token::Slash);
                pos += 1;
            }
            '%' => {
                tokens.push(Token::Percent);
                pos += 1;
            }
            '^' => {
                tokens.push(Token::Caret);
                pos += 1;
            }
            '~' => {
                tokens.push(Token::Tilde);
                pos += 1;
            }
            '(' => {
                tokens.push(Token::LParen);
                pos += 1;
            }
            ')' => {
                tokens.push(Token::RParen);
                pos += 1;
            }
            ',' => {
                tokens.push(Token::Comma);
                pos += 1;
            }

            '&' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '&' {
                    tokens.push(Token::And);
                    pos += 2;
                } else {
                    tokens.push(Token::Amp);
                    pos += 1;
                }
            }
            '|' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '|' {
                    tokens.push(Token::Or);
                    pos += 2;
                } else {
                    tokens.push(Token::Pipe);
                    pos += 1;
                }
            }
            '!' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '=' {
                    tokens.push(Token::NotEq);
                    pos += 2;
                } else {
                    tokens.push(Token::Bang);
                    pos += 1;
                }
            }
            '=' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '=' {
                    tokens.push(Token::Eq);
                    pos += 2;
                } else {
                    return Err(format!("位置 {} 处出现单独的 '='，请使用 '=='", pos));
                }
            }
            '<' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '=' {
                    tokens.push(Token::LtEq);
                    pos += 2;
                } else if pos + 1 < chars.len() && chars[pos + 1] == '<' {
                    tokens.push(Token::ShiftLeft);
                    pos += 2;
                } else {
                    tokens.push(Token::Lt);
                    pos += 1;
                }
            }
            '>' => {
                if pos + 1 < chars.len() && chars[pos + 1] == '=' {
                    tokens.push(Token::GtEq);
                    pos += 2;
                } else if pos + 1 < chars.len() && chars[pos + 1] == '>' {
                    tokens.push(Token::ShiftRight);
                    pos += 2;
                } else {
                    tokens.push(Token::Gt);
                    pos += 1;
                }
            }

            _ => return Err(format!("位置 {} 处出现非法字符 '{}'", pos, ch)),
        }
    }

    tokens.push(Token::Eof);
    Ok(tokens)
}

// ============================================================
//  单元测试
// ============================================================

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn tokenize_arithmetic() {
        let tokens = tokenize("a + b * 3.125").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("a".into()),
                Token::Plus,
                Token::Ident("b".into()),
                Token::Star,
                Token::Float(3.125),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_logical_and_comparison() {
        let tokens = tokenize("(x == 1) && (y != 0)").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::LParen,
                Token::Ident("x".into()),
                Token::Eq,
                Token::Int(1),
                Token::RParen,
                Token::And,
                Token::LParen,
                Token::Ident("y".into()),
                Token::NotEq,
                Token::Int(0),
                Token::RParen,
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_bitwise() {
        let tokens = tokenize("a & b | c ^ ~d << 2 >> 1").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("a".into()),
                Token::Amp,
                Token::Ident("b".into()),
                Token::Pipe,
                Token::Ident("c".into()),
                Token::Caret,
                Token::Tilde,
                Token::Ident("d".into()),
                Token::ShiftLeft,
                Token::Int(2),
                Token::ShiftRight,
                Token::Int(1),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_comparison_operators() {
        let tokens = tokenize("a > b < c >= d <= e").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("a".into()),
                Token::Gt,
                Token::Ident("b".into()),
                Token::Lt,
                Token::Ident("c".into()),
                Token::GtEq,
                Token::Ident("d".into()),
                Token::LtEq,
                Token::Ident("e".into()),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_unary_operators() {
        let tokens = tokenize("!a + -b").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Bang,
                Token::Ident("a".into()),
                Token::Plus,
                Token::Minus,
                Token::Ident("b".into()),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_kks_identifier() {
        let tokens = tokenize("9CYE91GH201_SL1 * 1000").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("9CYE91GH201_SL1".into()),
                Token::Star,
                Token::Int(1000),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_error_single_equal() {
        let result = tokenize("a = b");
        assert!(result.is_err());
    }

    #[test]
    fn tokenize_error_illegal_char() {
        let result = tokenize("a @ b");
        assert!(result.is_err());
    }

    #[test]
    fn tokenize_modulo() {
        let tokens = tokenize("a % 3").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("a".into()),
                Token::Percent,
                Token::Int(3),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_empty() {
        let tokens = tokenize("").unwrap();
        assert_eq!(tokens, vec![Token::Eof]);
    }

    #[test]
    fn tokenize_integer() {
        let tokens = tokenize("42").unwrap();
        assert_eq!(tokens, vec![Token::Int(42), Token::Eof]);
    }

    #[test]
    fn tokenize_or_operator() {
        let tokens = tokenize("a || b").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("a".into()),
                Token::Or,
                Token::Ident("b".into()),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_if_commas() {
        let tokens = tokenize("IF(a == 1, b, 4)").unwrap();
        assert_eq!(
            tokens,
            vec![
                Token::Ident("IF".into()),
                Token::LParen,
                Token::Ident("a".into()),
                Token::Eq,
                Token::Int(1),
                Token::Comma,
                Token::Ident("b".into()),
                Token::Comma,
                Token::Int(4),
                Token::RParen,
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_scientific_floats_and_preserve_kks_identifiers() {
        assert_eq!(
            tokenize("1.0e-3 + 2.5E+4 + 1.5e2 + 1e-3 + 1e+3").unwrap(),
            vec![
                Token::Float(1.0e-3),
                Token::Plus,
                Token::Float(2.5e4),
                Token::Plus,
                Token::Float(1.5e2),
                Token::Plus,
                Token::Float(1e-3),
                Token::Plus,
                Token::Float(1e3),
                Token::Eof,
            ]
        );
        assert_eq!(
            tokenize("1E01 + 10LCA01CP001 + 1CYE01").unwrap(),
            vec![
                Token::Ident("1E01".into()),
                Token::Plus,
                Token::Ident("10LCA01CP001".into()),
                Token::Plus,
                Token::Ident("1CYE01".into()),
                Token::Eof,
            ]
        );
    }

    #[test]
    fn tokenize_rejects_malformed_floats_instead_of_falling_through_to_ident() {
        assert!(tokenize("1.2abc").is_err());
        assert!(tokenize("1.2_x").is_err());
        assert!(tokenize("1.2.3").is_err());
        assert!(tokenize("1.0e").is_err());
        assert!(tokenize("1.0e+").is_err());
        assert!(tokenize("1.0e-abc").is_err());
        assert!(tokenize("1.0e3abc").is_err());
        assert!(tokenize("1e-3abc").is_err());
        assert!(tokenize("1.0e400").is_err());
        assert!(tokenize("1e+400").is_err());
    }
}
