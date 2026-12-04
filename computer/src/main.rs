mod computer;

use std::io::{self, BufRead, Write};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use computer::backend::{self, Desktop};
use computer::policy::{self, Denylist, GrantRequest};
use computer::{
    Action, CaptureMode, Grant, GrantState, GrantView, InputPolicy, Refusal,
    AGENT_REGRANT_COOLDOWN, DEFAULT_ACTION_BUDGET, DEFAULT_IDLE_EXPIRY,
};

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Request {
    id: String,
    op: String,
    #[serde(default)]
    params: Value,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Response {
    id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    value: Option<Value>,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<ErrorPayload>,
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct ErrorPayload {
    code: String,
    message: String,
}

impl From<Refusal> for ErrorPayload {
    fn from(refusal: Refusal) -> Self {
        Self {
            code: refusal.code().to_string(),
            message: refusal.message(),
        }
    }
}

struct Broker {
    desktop: Box<dyn Desktop>,
    denylist: Denylist,
    grant: Option<Grant>,
    stopped_at: Option<Instant>,
}

impl Broker {
    fn new(desktop: Box<dyn Desktop>) -> Self {
        Self {
            desktop,
            denylist: Denylist::default(),
            grant: None,
            stopped_at: None,
        }
    }

    fn cooldown_remaining_ms(&self, now: Instant) -> u64 {
        match self.stopped_at {
            Some(stopped) => {
                let elapsed = now.duration_since(stopped);
                if elapsed < AGENT_REGRANT_COOLDOWN {
                    (AGENT_REGRANT_COOLDOWN - elapsed).as_millis() as u64
                } else {
                    0
                }
            }
            None => 0,
        }
    }

    fn active_grant_view(&mut self, now: Instant) -> Option<GrantView> {
        if let Some(grant) = &mut self.grant {
            if grant.state == GrantState::Active && grant.expired_at(now) {
                grant.state = GrantState::Expired;
            }
            if grant.state == GrantState::Active {
                return Some(grant.view(now));
            }
        }
        None
    }

    fn handle(&mut self, op: &str, params: Value) -> Result<Value, Refusal> {
        let now = Instant::now();
        match op {
            "ping" => Ok(json!({ "ok": true, "version": env!("CARGO_PKG_VERSION") })),
            "capabilities" => {
                let caps = self.desktop.capabilities();
                let active_grant = self.active_grant_view(now);
                let cooldown_ms = self.cooldown_remaining_ms(now);
                Ok(json!({
                    "capabilities": caps,
                    "activeGrant": active_grant,
                    "cooldownRemainingMs": cooldown_ms,
                }))
            }
            "permission.request" => {
                let state = self.desktop.request_permission().map_err(Refusal::from)?;
                Ok(json!({
                    "permission": state,
                    "capabilities": self.desktop.capabilities(),
                }))
            }
            "targets.list" => {
                let targets = policy::list_targets(self.desktop.as_ref(), &self.denylist)?;
                Ok(json!({ "targets": targets }))
            }
            "grant.status" => Ok(json!({
                "activeGrant": self.active_grant_view(now),
                "cooldownRemainingMs": self.cooldown_remaining_ms(now),
            })),
            "grant.ensure" => {
                #[derive(Deserialize)]
                #[serde(rename_all = "camelCase")]
                struct EnsureParams {
                    session_id: String,
                    #[serde(default)]
                    target_id: Option<String>,
                    #[serde(default)]
                    action_budget: Option<u32>,
                    #[serde(default)]
                    idle_expiry_sec: Option<u64>,
                    #[serde(default)]
                    capture: Option<CaptureMode>,
                }
                let p: EnsureParams = serde_json::from_value(params)
                    .map_err(|e| Refusal::ActionRejected(format!("invalid params: {e}")))?;
                if let Some(existing) = &mut self.grant {
                    if existing.state == GrantState::Active && existing.expired_at(now) {
                        existing.state = GrantState::Expired;
                    }
                    if existing.state == GrantState::Active && existing.session_id == p.session_id {
                        return Ok(json!({ "grant": existing.view(now) }));
                    }
                }
                policy::agent_mint_allowed(self.stopped_at, now)?;
                let grant = policy::create_grant(
                    self.desktop.as_ref(),
                    self.grant.as_ref(),
                    &self.denylist,
                    GrantRequest {
                        target_id: p.target_id,
                        session_id: p.session_id,
                        input_policy: InputPolicy::AutonomousInScope,
                        capture: p.capture.unwrap_or(CaptureMode::A11yAndPixels),
                        action_budget: p.action_budget.unwrap_or(DEFAULT_ACTION_BUDGET),
                        idle_expiry: p
                            .idle_expiry_sec
                            .map(Duration::from_secs)
                            .unwrap_or(DEFAULT_IDLE_EXPIRY),
                    },
                    now,
                )?;
                let view = grant.view(now);
                self.grant = Some(grant);
                Ok(json!({ "grant": view }))
            }
            "grant.revoke" => {
                #[derive(Deserialize, Default)]
                #[serde(rename_all = "camelCase")]
                struct RevokeParams {
                    #[serde(default)]
                    by_user: Option<bool>,
                    #[serde(default)]
                    clear_cooldown: Option<bool>,
                }
                let p: RevokeParams = serde_json::from_value(params).unwrap_or_default();
                let active_grant = self.active_grant_view(now);
                if let Some(grant) = &mut self.grant {
                    policy::revoke(grant, false);
                }
                if p.clear_cooldown.unwrap_or(false) {
                    self.stopped_at = None;
                } else if p.by_user.unwrap_or(true) {
                    self.stopped_at = Some(now);
                }
                Ok(json!({
                    "revoked": active_grant.is_some(),
                    "sessionId": active_grant.map(|grant| grant.session_id),
                    "cooldownRemainingMs": self.cooldown_remaining_ms(now),
                }))
            }
            "window.bind" => {
                #[derive(Deserialize)]
                #[serde(rename_all = "camelCase")]
                struct BindParams {
                    grant_id: String,
                    session_id: Option<String>,
                    target_id: String,
                    expected_revision: Option<u32>,
                }
                let p: BindParams = serde_json::from_value(params)
                    .map_err(|e| Refusal::ActionRejected(format!("invalid params: {e}")))?;
                let grant = policy::usable_grant(
                    self.grant.as_mut(),
                    &p.grant_id,
                    p.session_id.as_deref(),
                    now,
                )?;
                if p.expected_revision
                    .is_some_and(|revision| revision != grant.revision)
                {
                    return Err(Refusal::StaleRevision);
                }
                policy::bind_target(self.desktop.as_ref(), grant, &self.denylist, &p.target_id)?;
                grant.last_activity = now;
                Ok(json!({ "grant": grant.view(now) }))
            }
            "inspect" => {
                #[derive(Deserialize)]
                #[serde(rename_all = "camelCase")]
                struct InspectParams {
                    grant_id: String,
                    session_id: Option<String>,
                    target_id: Option<String>,
                    expected_revision: Option<u32>,
                }
                let p: InspectParams = serde_json::from_value(params)
                    .map_err(|e| Refusal::ActionRejected(format!("invalid params: {e}")))?;
                let grant = policy::usable_grant(
                    self.grant.as_mut(),
                    &p.grant_id,
                    p.session_id.as_deref(),
                    now,
                )?;
                let inspection = policy::inspect_bound(
                    self.desktop.as_ref(),
                    grant,
                    &self.denylist,
                    p.target_id.as_deref(),
                    p.expected_revision,
                    now,
                )?;
                Ok(json!({
                    "inspection": inspection,
                    "grant": grant.view(now),
                }))
            }
            "act" => {
                #[derive(Deserialize)]
                #[serde(rename_all = "camelCase")]
                struct ActParams {
                    grant_id: String,
                    session_id: Option<String>,
                    expected_revision: Option<u32>,
                    action: Action,
                    target_id: Option<String>,
                }
                let p: ActParams = serde_json::from_value(params)
                    .map_err(|e| Refusal::ActionRejected(format!("invalid params: {e}")))?;
                let grant = policy::usable_grant(
                    self.grant.as_mut(),
                    &p.grant_id,
                    p.session_id.as_deref(),
                    now,
                )?;
                if p.target_id
                    .as_deref()
                    .is_some_and(|id| id != grant.target.target_id)
                {
                    return Err(Refusal::ScopeViolation);
                }
                let result = policy::act(
                    self.desktop.as_ref(),
                    grant,
                    &self.denylist,
                    p.expected_revision,
                    &p.action,
                    now,
                )?;
                Ok(json!({
                    "result": result,
                    "grant": grant.view(now),
                }))
            }
            "screenshot" => {
                #[derive(Deserialize)]
                #[serde(rename_all = "camelCase")]
                struct ShotParams {
                    grant_id: String,
                    session_id: Option<String>,
                    output_path: String,
                    target_id: Option<String>,
                    expected_revision: Option<u32>,
                }
                let p: ShotParams = serde_json::from_value(params)
                    .map_err(|e| Refusal::ActionRejected(format!("invalid params: {e}")))?;
                let grant = policy::usable_grant(
                    self.grant.as_mut(),
                    &p.grant_id,
                    p.session_id.as_deref(),
                    now,
                )?;
                if p.target_id
                    .as_deref()
                    .is_some_and(|id| id != grant.target.target_id)
                {
                    return Err(Refusal::ScopeViolation);
                }
                policy::capture(
                    self.desktop.as_ref(),
                    grant,
                    &self.denylist,
                    p.expected_revision,
                    now,
                    |target| capture_window(target, &p.output_path),
                )?;
                Ok(json!({
                    "path": p.output_path,
                    "bounds": grant.bounds,
                    "grant": grant.view(now),
                }))
            }
            _ => Err(Refusal::ActionRejected(format!("unknown operation: {op}"))),
        }
    }
}

#[cfg(target_os = "macos")]
fn capture_window(target: &computer::TargetRef, output_path: &str) -> Result<(), Refusal> {
    if target.window == 0 {
        return Err(Refusal::ScopeViolation);
    }
    let status = std::process::Command::new("/usr/sbin/screencapture")
        .args([
            "-x",
            "-o",
            "-t",
            "png",
            "-l",
            &target.window.to_string(),
            output_path,
        ])
        .stdout(std::process::Stdio::null())
        .status()
        .map_err(|e| Refusal::Internal(format!("screencapture failed: {e}")))?;
    if !status.success() {
        return Err(Refusal::OsPermissionMissing);
    }
    Ok(())
}

#[cfg(target_os = "windows")]
use computer::capture_window;

#[cfg(not(any(target_os = "macos", target_os = "windows")))]
fn capture_window(_target: &computer::TargetRef, _output_path: &str) -> Result<(), Refusal> {
    Err(Refusal::ActionRejected(
        "window screenshot is currently supported via accessibility inspect on this platform"
            .into(),
    ))
}

fn main() {
    #[cfg(target_os = "windows")]
    computer::declare_process_awareness();

    let mut broker = Broker::new(backend::active());
    let stdin = io::stdin();
    let stdout = io::stdout();
    let mut out = io::BufWriter::new(stdout.lock());

    let _ = writeln!(
        out,
        "{}",
        json!({
            "event": "ready",
            "version": env!("CARGO_PKG_VERSION"),
            "capabilities": broker.desktop.capabilities(),
        })
    );
    let _ = out.flush();

    for line in stdin.lock().lines() {
        let line = match line {
            Ok(line) => line,
            Err(_) => break,
        };
        let trimmed = line.trim();
        if trimmed.is_empty() {
            continue;
        }
        let response = match serde_json::from_str::<Request>(trimmed) {
            Ok(req) => match broker.handle(&req.op, req.params) {
                Ok(value) => Response {
                    id: req.id,
                    value: Some(value),
                    error: None,
                },
                Err(refusal) => Response {
                    id: req.id,
                    value: None,
                    error: Some(refusal.into()),
                },
            },
            Err(err) => Response {
                id: String::new(),
                value: None,
                error: Some(ErrorPayload {
                    code: "INVALID_JSON".into(),
                    message: format!("invalid request JSON: {err}"),
                }),
            },
        };
        if let Ok(encoded) = serde_json::to_string(&response) {
            if writeln!(out, "{encoded}").is_err() || out.flush().is_err() {
                break;
            }
        }
    }
}
