// See /internal/apps/README.md for more information.
import "encoding/json"

#scenarios: [
    {
        name: "unit-of-work/v1",
    },
    {
        name: "unit-of-work/v2",
    },
    {
        name: "memory-leak/goroutine",
    },
    {
        name: "memory-leak/heap",
    },
    {
        name: "memory-leak/goroutine-heap"
    },
    {
        name: "crashtracker/panic",
    },
]

#args: {
    rps: {
        env: "DD_TEST_APPS_REQUESTS_PER_SECOND",
        type: "number",
        description: "Requests per second",
        default: 5,
    },
    scenario_duration: {
        env: "DD_TEST_APPS_TOTAL_DURATION",
        type: "string",
        description: "Scenario duration",
        default: "10m",
    },
    profile_period: {
        env: "DD_TEST_APPS_PROFILE_PERIOD",
        type: "string",
        description: "Profile period",
        default: "60s",
    },
    tags: {
        env: false,
        type: "string",
        description: "Extra DD_TAGS",
        default: "trigger:manual",
    },
}

#envs: [
    {
        name: "prod",
        site: "datadoghq.com",
    },
    {
        name: "staging",
        site: "datad0g.com",
        policy: "dd-trace-go-staging",
    },
]

#inputs: {
    inputs: {
        [string]: _,

        for env in #envs {
            "env: \(env.name)": {
                type: "boolean",
                default: true,
            },
        }

        for name, arg in #args {
            "arg: \(name)": {
                type: arg.type,
                default: arg.default,
                description: arg.description,
            },
        }

        scenarios: {
            type: "string",
            default: json.Marshal([
                for scenario in #scenarios {
                    scenario.name
                }
            ]),
            description: "Scenarios to run"
        },
    }
}

name: "Test Apps"
on: {
    // used by nightly cron schedule triggers
    workflow_call: #inputs & {
        inputs: {
            [=~ "scenario:"]: {default: true},
            ref: {
                description: "The branch to run the workflow on",
                required: false,
                type: "string",
            },
        } 
    },

    // used for manual triggering
    workflow_dispatch: #inputs & {
        inputs: {[=~ "scenario:"]: {default: false}}
    }
}

env: {
  // Fall back to `direct` on any proxy error (5xx, timeout, dropped stream) -- not just 404/410,
  // which is all a comma-separated GOPROXY falls through on.
  GOPROXY: "https://proxy.golang.org|direct",
  DD_ENV: "github",
  DD_TAGS: "github_run_id:${{ github.run_id }} github_run_number:${{ github.run_number }} ${{ inputs['arg: tags'] }}",
}

permissions: {
    contents: "read",
    "id-token": "write",
}

jobs: {
    for i, scenario in #scenarios {
        for j, env in #envs {
            "job-\(i)-\(j)": {
                name: "\(scenario.name) (\(env.name))",
                "runs-on": "ubuntu-latest",

                #if_scenario: "contains(fromJSON(inputs['scenarios']), '\(scenario.name)')",
                #if_env: "inputs['env: \(env.name)']",
                
                if: "\(#if_scenario) && \(#if_env)"
                steps: [
                    {
                        name: "Checkout Code",
                        uses: "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", // v7.0.1
                        with: {
                        "persist-credentials": false,
                        ref:                   "${{ inputs.ref || github.ref }}",
                    },
                    },
                    {
                        name: "Get Datadog credentials",
                        if env.name == "prod" {
                            id: "dd-wif",
                            uses: "DataDog/datadog-workload-identity-federation-github-action/intake@c99aa70b13689969f606ae732c7f9eaaeb44cd70", // v1.1.0
                            with: {
                                org_uuid: "${{ secrets.DATADOG_ORG_UUID }}",
                                site: "\(env.site)",
                                exchange_retries: 5,
                            },
                        },
                        if env.name != "prod" {
                            id: "dd-sts",
                            uses: "DataDog/dd-sts-action@639d841c72f15e4e77747bd726ef8105ce971da2",
                            with: {
                                policy: "\(env.policy)",
                            },
                        },
                    },
                    {
                        name: "Start Agent",
                        uses: "datadog/agent-github-action@8240b406d73cb84cd5085a3919a78f59c258da3a", // v1.3.1
                        with: {
                            if env.name == "prod" {
                                api_key: "${{ steps.dd-wif.outputs.api_key }}",
                            },
                            if env.name != "prod" {
                                api_key: "${{ steps.dd-sts.outputs.api_key }}",
                            },
                            datadog_site: "\(env.site)",
                        },
                    },
                    {
                        name: "Setup Go"
                        uses: "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5", // v7.1.0
                        with: {
                            "go-version": "stable",
                            "check-latest": true,
                            cache: true,
                        },
                    },
                    {
                        name: "Run Scenario"
                        env: {
                            // args.env is (string|false), so we use null coalescing to type cast to string
                            for name, arg in #args if (*(arg.env&string) | "") != "" {
                                "\(arg.env)": "${{ inputs['arg: \(name)'] }}",
                            }
                        },
                        run: "cd ./internal/apps && ./run-scenario.bash '\(scenario.name)'"
                    },
                ]
            }
        },
    },
}