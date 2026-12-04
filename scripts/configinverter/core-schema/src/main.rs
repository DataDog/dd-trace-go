// Copyright 2026-Present Datadog, Inc. https://www.datadoghq.com/
// SPDX-License-Identifier: Apache-2.0

use std::{env, error::Error, fs, io, path::Path};

use libdd_config_core::{
    BooleanSyntax, ConfigSchema, ParsePolicy, Resolution, ResolveInputs, TransformRegistry,
};
use serde_json::Value;

fn main() -> Result<(), Box<dyn Error>> {
    let path = env::args_os()
        .nth(1)
        .ok_or("expected a configuration manifest path")?;
    let schema = compile_schema(Path::new(&path))?;
    let Resolution::Complete(snapshot) = schema.resolve(ResolveInputs::default())? else {
        return Err("Go schema requires host transforms during generation".into());
    };
    if !snapshot.diagnostics().is_empty() {
        return Err(format!(
            "invalid configuration defaults: {:?}",
            snapshot.diagnostics()
        )
        .into());
    }
    serde_json::to_writer(
        io::stdout().lock(),
        &snapshot.settings().collect::<Vec<_>>(),
    )?;
    Ok(())
}

fn compile_schema(path: &Path) -> Result<ConfigSchema, Box<dyn Error>> {
    let bytes = fs::read(path)?;
    let mut manifest: Value = serde_json::from_slice(&bytes)?;
    let sections = manifest
        .as_object_mut()
        .ok_or("expected a configuration manifest object")?;

    // This compiler resolves defaults. The pinned core reads a single catalog.
    let bytes = match sections.remove("programmaticConfigurations") {
        Some(Value::Object(programmatic)) => {
            let supported = sections
                .get_mut("supportedConfigurations")
                .and_then(Value::as_object_mut)
                .ok_or("expected a supportedConfigurations object")?;
            for (name, definitions) in programmatic {
                if supported.contains_key(&name) {
                    return Err(format!("ambiguous configuration name {name}").into());
                }
                supported.insert(name, definitions);
            }
            serde_json::to_vec(&manifest)?
        }
        Some(_) => return Err("expected a programmaticConfigurations object".into()),
        None => bytes,
    };

    Ok(ConfigSchema::from_bytes(
        &bytes,
        ParsePolicy {
            booleans: BooleanSyntax::Go,
            ..ParsePolicy::default()
        },
        &TransformRegistry::with_builtins(),
    )?)
}

#[cfg(test)]
mod tests {
    use std::path::Path;

    use libdd_config_core::{Number, Origin, Resolution, ResolveInputs, Value};

    use super::compile_schema;

    const MANIFEST_PATH: &str = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../internal/env/supported_configurations.json"
    );

    #[test]
    fn resolves_the_rule_rate_and_code_sampler_independently() {
        let schema = compile_schema(Path::new(MANIFEST_PATH)).unwrap();

        for name in ["sampleRate", "ingestion.sampleRate"] {
            let inputs: ResolveInputs = serde_json::from_value(serde_json::json!({
                "layers": [
                    {
                        "origin": "env_var",
                        "entries": [{"name": "DD_TRACE_SAMPLE_RATE", "value": "0.75"}]
                    },
                    {
                        "origin": "code",
                        "entries": [{"name": name, "value": {"kind": "number", "value": 0.5}}]
                    }
                ]
            }))
            .unwrap();
            let Resolution::Complete(snapshot) = schema.resolve(inputs).unwrap() else {
                panic!("configuration requires a host transform");
            };
            let rule = snapshot.get("DD_TRACE_SAMPLE_RATE").unwrap();
            assert_eq!(rule.origin, Origin::EnvVar, "{name}");
            assert_eq!(rule.value, Value::Number(Number::Float(0.75)));
            let code = snapshot.get("sampleRate").unwrap();
            assert_eq!(code.origin, Origin::Code, "{name}");
            assert_eq!(code.value, Value::Number(Number::Float(0.5)));
        }
    }

    #[test]
    fn resolves_fractional_trace_rate_limits() {
        let schema = compile_schema(Path::new(MANIFEST_PATH)).unwrap();
        let code = serde_json::json!({"kind": "number", "value": 2.75});
        for (origin, name, value) in [
            (
                Origin::EnvVar,
                "DD_TRACE_RATE_LIMIT",
                serde_json::json!("2.75"),
            ),
            (Origin::Code, "rateLimit", code.clone()),
            (Origin::Code, "ingestion.rateLimit", code),
        ] {
            let inputs: ResolveInputs = serde_json::from_value(serde_json::json!({
                "layers": [{"origin": origin, "entries": [{"name": name, "value": value}]}]
            }))
            .unwrap();
            let Resolution::Complete(snapshot) = schema.resolve(inputs).unwrap() else {
                panic!("configuration requires a host transform");
            };
            let setting = snapshot.get("DD_TRACE_RATE_LIMIT").unwrap();
            assert_eq!(setting.origin, origin, "{name}");
            assert_eq!(setting.value, Value::Number(Number::Float(2.75)), "{name}");
        }
    }
}
